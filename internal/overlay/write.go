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

	"github.com/bjalbor/s3-layer-proxy/internal/layer"
)

// PutObject always writes to the layer – regardless of whether the object
// exists in the source – and lifts a tombstone, if any.
func (b *Backend) PutObject(ctx context.Context, in s3response.PutObjectInput) (s3response.PutObjectOutput, error) {
	bucket, key := aws.ToString(in.Bucket), aws.ToString(in.Key)

	// Checksum: with aws-chunked and a trailer the chunk reader of versitygw
	// verifies it itself; otherwise a HashReader verifies/computes it.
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

// DeleteObject removes an object from the client's point of view. If it exists
// in the source, a tombstone remains in the layer; the source is untouched.
func (b *Backend) DeleteObject(ctx context.Context, in *s3.DeleteObjectInput) (*s3.DeleteObjectOutput, error) {
	if err := b.deleteObject(ctx, aws.ToString(in.Bucket), aws.ToString(in.Key), in.IfMatch); err != nil {
		return nil, err
	}
	return &s3.DeleteObjectOutput{}, nil
}

// DeleteObjects deletes several objects; errors are reported per key.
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
		return nil // already deleted, no request to the source needed
	}
	srcETag, srcExists, err := b.sourceETag(ctx, bucket, key)
	if err != nil {
		return err // when in doubt, change nothing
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
		return nil // S3: deleting a missing object succeeds
	}
	return b.store.Delete(bucket, key, srcExists)
}

// sourceETag returns the ETag and existence of an object in the source.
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

// writeCheck returns, for conditional writes (If-Match/If-None-Match), the
// check function for layer.Commit, otherwise nil. The state of the source is
// determined beforehand (only relevant if the layer has no entry); the actual
// check happens atomically in the write transaction.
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

// checkWritePreconditions evaluates If-Match/If-None-Match of a write request
// against the current state (S3 semantics for conditional PUTs).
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
