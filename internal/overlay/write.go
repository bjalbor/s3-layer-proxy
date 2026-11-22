package overlay

import (
	"context"
	"errors"
	"io"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/versity/versitygw/backend"
	"github.com/versity/versitygw/s3api/middlewares"
	"github.com/versity/versitygw/s3api/utils"
	"github.com/versity/versitygw/s3err"
	"github.com/versity/versitygw/s3response"

	"s3-layer-proxy/internal/layer"
)

// PutObject schreibt immer in den Layer – unabhängig davon, ob das Objekt in
// der Quelle existiert – und hebt einen evtl. Tombstone auf.
func (b *Backend) PutObject(ctx context.Context, in s3response.PutObjectInput) (s3response.PutObjectOutput, error) {
	bucket, key := aws.ToString(in.Bucket), aws.ToString(in.Key)

	// Checksumme: Bei aws-chunked mit Trailer prüft der Chunk-Reader von
	// versitygw selbst; sonst prüft/berechnet ein HashReader.
	algo, expected := requestedChecksum(in)
	chRdr, trailing := in.Body.(middlewares.ChecksumReader)
	trailing = trailing && chRdr.Algorithm() != ""
	var body io.Reader = in.Body
	var hr *utils.HashReader
	if trailing {
		algo = types.ChecksumAlgorithm(strings.ToUpper(chRdr.Algorithm()))
	} else {
		var err error
		hr, err = utils.NewHashReader(body, expected, hashType(algo))
		if err != nil {
			return s3response.PutObjectOutput{}, err
		}
		body = hr
	}

	check, err := b.writeCheck(ctx, bucket, key, in.IfMatch, in.IfNoneMatch)
	if err != nil {
		return s3response.PutObjectOutput{}, err
	}

	st, err := b.store.Stage(body)
	if err != nil {
		return s3response.PutObjectOutput{}, err
	}
	defer st.Discard()

	sum := ""
	if trailing {
		sum = chRdr.Checksum()
	} else {
		sum = hr.Sum()
	}

	e, err := b.store.Commit(bucket, key, st, layer.Entry{
		ETag:               `"` + st.MD5 + `"`,
		Modified:           b.now(),
		ContentType:        aws.ToString(in.ContentType),
		ContentEncoding:    aws.ToString(in.ContentEncoding),
		ContentDisposition: aws.ToString(in.ContentDisposition),
		ContentLanguage:    aws.ToString(in.ContentLanguage),
		CacheControl:       aws.ToString(in.CacheControl),
		Expires:            aws.ToString(in.Expires),
		Metadata:           in.Metadata,
		ChecksumAlgorithm:  string(algo),
		ChecksumType:       string(types.ChecksumTypeFullObject),
		Checksum:           sum,
	}, check)
	if err != nil {
		return s3response.PutObjectOutput{}, err
	}
	size := e.Size
	out := s3response.PutObjectOutput{ETag: e.ETag, Size: &size}
	setPutChecksum(&out, e)
	return out, nil
}

// DeleteObject entfernt ein Objekt aus Sicht des Clients. Existiert es in der
// Quelle, bleibt ein Tombstone im Layer zurück; die Quelle bleibt unberührt.
func (b *Backend) DeleteObject(ctx context.Context, in *s3.DeleteObjectInput) (*s3.DeleteObjectOutput, error) {
	if err := b.deleteObject(ctx, aws.ToString(in.Bucket), aws.ToString(in.Key), in.IfMatch); err != nil {
		return nil, err
	}
	return &s3.DeleteObjectOutput{}, nil
}

// DeleteObjects löscht mehrere Objekte; Fehler werden pro Key gemeldet.
func (b *Backend) DeleteObjects(ctx context.Context, in *s3.DeleteObjectsInput) (s3response.DeleteResult, error) {
	var res s3response.DeleteResult
	if in.Delete == nil {
		return res, nil
	}
	for _, obj := range in.Delete.Objects {
		err := b.deleteObject(ctx, aws.ToString(in.Bucket), aws.ToString(obj.Key), obj.ETag)
		if err == nil {
			res.Deleted = append(res.Deleted, types.DeletedObject{Key: obj.Key})
			continue
		}
		code, msg := "InternalError", err.Error()
		var ae s3err.APIError
		if errors.As(err, &ae) {
			code, msg = ae.Code, ae.Description
		}
		res.Error = append(res.Error, types.Error{Key: obj.Key, Code: aws.String(code), Message: aws.String(msg)})
	}
	return res, nil
}

func (b *Backend) deleteObject(ctx context.Context, bucket, key string, ifMatch *string) error {
	e, local, err := b.store.Get(bucket, key)
	if err != nil {
		return err
	}
	if local && e.State == layer.Tombstone && nonEmpty(ifMatch) == nil {
		return nil // bereits gelöscht, keine Anfrage an die Quelle nötig
	}
	srcETag, srcExists, err := b.sourceETag(ctx, bucket, key)
	if err != nil {
		return err // im Zweifel nichts ändern
	}
	if nonEmpty(ifMatch) != nil {
		etag, exists := srcETag, srcExists
		if local {
			etag, exists = e.ETag, e.State == layer.Live
		}
		if !exists || !backend.AreEtagsSame(etag, *ifMatch) {
			return s3err.GetAPIError(s3err.ErrPreconditionFailed)
		}
	}
	if !local && !srcExists {
		return nil // S3: Löschen eines nicht existierenden Objekts ist erfolgreich
	}
	return b.store.Delete(bucket, key, srcExists)
}

// sourceETag liefert ETag und Existenz eines Objekts in der Quelle.
func (b *Backend) sourceETag(ctx context.Context, bucket, key string) (string, bool, error) {
	head, err := b.src.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	switch {
	case err == nil:
		return aws.ToString(head.ETag), true, nil
	case errors.Is(err, errNoSuchKey):
		return "", false, nil
	default:
		return "", false, err
	}
}

// writeCheck liefert für bedingte Schreibzugriffe (If-Match/If-None-Match) die
// Prüffunktion für layer.Commit, sonst nil. Der Zustand der Quelle wird vorab
// ermittelt (nur relevant, wenn der Layer keinen Eintrag hat); die eigentliche
// Prüfung erfolgt atomar in der Schreibtransaktion.
func (b *Backend) writeCheck(ctx context.Context, bucket, key string, ifMatch, ifNoneMatch *string) (func(*layer.Entry) error, error) {
	if nonEmpty(ifMatch) == nil && nonEmpty(ifNoneMatch) == nil {
		return nil, nil
	}
	srcETag, srcExists, err := b.sourceETag(ctx, bucket, key)
	if err != nil {
		return nil, err
	}
	return func(old *layer.Entry) error {
		etag, exists := srcETag, srcExists
		if old != nil {
			etag, exists = old.ETag, old.State == layer.Live
		}
		return checkWritePreconditions(etag, exists, ifMatch, ifNoneMatch)
	}, nil
}

// checkWritePreconditions wertet If-Match/If-None-Match eines schreibenden
// Requests gegen den aktuellen Zustand aus (S3-Semantik für bedingte PUTs).
func checkWritePreconditions(etag string, exists bool, ifMatch, ifNoneMatch *string) error {
	if m := nonEmpty(ifMatch); m != nil {
		if !exists {
			return errNoSuchKey
		}
		if *m != "*" && !backend.AreEtagsSame(etag, *m) {
			return s3err.GetAPIError(s3err.ErrPreconditionFailed)
		}
	}
	if m := nonEmpty(ifNoneMatch); m != nil && exists {
		if *m == "*" || backend.AreEtagsSame(etag, *m) {
			return s3err.GetAPIError(s3err.ErrPreconditionFailed)
		}
	}
	return nil
}
