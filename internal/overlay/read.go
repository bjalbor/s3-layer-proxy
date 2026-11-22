package overlay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/versity/versitygw/backend"
	"github.com/versity/versitygw/s3err"

	"s3-layer-proxy/internal/layer"
)

var (
	errNoSuchKey   = s3err.GetAPIError(s3err.ErrNoSuchKey)
	errNotModified = s3err.GetAPIError(s3err.ErrNotModified)
)

// Auflösung beim Lesen: Layer (live → Layer, Tombstone → NoSuchKey), sonst Quelle.

func (b *Backend) HeadObject(ctx context.Context, in *s3.HeadObjectInput) (*s3.HeadObjectOutput, error) {
	e, ok, err := b.store.Get(aws.ToString(in.Bucket), aws.ToString(in.Key))
	if err != nil {
		return nil, err
	}
	if !ok {
		return b.src.HeadObject(ctx, &s3.HeadObjectInput{
			Bucket:            in.Bucket,
			Key:               in.Key,
			Range:             nonEmpty(in.Range),
			PartNumber:        in.PartNumber,
			IfMatch:           nonEmpty(in.IfMatch),
			IfNoneMatch:       nonEmpty(in.IfNoneMatch),
			IfModifiedSince:   in.IfModifiedSince,
			IfUnmodifiedSince: in.IfUnmodifiedSince,
		})
	}
	if e.State == layer.Tombstone {
		return nil, errNoSuchKey
	}

	out := headOutput(e)
	err = backend.EvaluatePreconditions(e.ETag, e.Modified, backend.PreConditions{
		IfMatch: nonEmpty(in.IfMatch), IfNoneMatch: nonEmpty(in.IfNoneMatch),
		IfModSince: in.IfModifiedSince, IfUnmodeSince: in.IfUnmodifiedSince,
	})
	if errors.Is(err, errNotModified) {
		return out, err
	}
	if err != nil {
		return nil, err
	}
	start, length, valid, err := backend.ParseObjectRange(e.Size, aws.ToString(in.Range))
	if err != nil {
		return nil, err
	}
	out.ContentLength = &length
	if valid {
		out.ContentRange = contentRange(start, length, e.Size)
	}
	if in.ChecksumMode == types.ChecksumModeEnabled && !valid {
		setHeadChecksum(out, e)
	}
	return out, nil
}

func (b *Backend) GetObject(ctx context.Context, in *s3.GetObjectInput) (*s3.GetObjectOutput, error) {
	e, f, ok, err := b.store.OpenObject(aws.ToString(in.Bucket), aws.ToString(in.Key))
	if err != nil {
		return nil, err
	}
	if !ok {
		return b.getFromSource(ctx, in)
	}
	if f == nil { // Tombstone
		return nil, errNoSuchKey
	}

	out := getOutput(e)
	err = backend.EvaluatePreconditions(e.ETag, e.Modified, backend.PreConditions{
		IfMatch: nonEmpty(in.IfMatch), IfNoneMatch: nonEmpty(in.IfNoneMatch),
		IfModSince: in.IfModifiedSince, IfUnmodeSince: in.IfUnmodifiedSince,
	})
	if err != nil {
		f.Close()
		if errors.Is(err, errNotModified) {
			return out, err
		}
		return nil, err
	}
	start, length, valid, err := backend.ParseObjectRange(e.Size, aws.ToString(in.Range))
	if err != nil {
		f.Close()
		return nil, err
	}
	out.ContentLength = &length
	if valid {
		out.ContentRange = contentRange(start, length, e.Size)
	} else if in.ChecksumMode == types.ChecksumModeEnabled {
		setGetChecksum(out, e)
	}
	out.Body = sectionReadCloser{io.NewSectionReader(f, start, length), f}
	return out, nil
}

func (b *Backend) getFromSource(ctx context.Context, in *s3.GetObjectInput) (*s3.GetObjectOutput, error) {
	out, err := b.src.GetObject(ctx, &s3.GetObjectInput{
		Bucket:            in.Bucket,
		Key:               in.Key,
		Range:             nonEmpty(in.Range),
		PartNumber:        in.PartNumber,
		IfMatch:           nonEmpty(in.IfMatch),
		IfNoneMatch:       nonEmpty(in.IfNoneMatch),
		IfModifiedSince:   in.IfModifiedSince,
		IfUnmodifiedSince: in.IfUnmodifiedSince,
		ChecksumMode:      in.ChecksumMode,
	})
	if errors.Is(err, errNotModified) {
		// Ein 304 wiederholt die beschreibenden Header des Objekts; versitygw
		// setzt sie nur, wenn neben dem Fehler ein Output geliefert wird.
		head, herr := b.src.HeadObject(ctx, &s3.HeadObjectInput{Bucket: in.Bucket, Key: in.Key})
		if herr != nil {
			return nil, err
		}
		return &s3.GetObjectOutput{
			ETag: head.ETag, LastModified: head.LastModified, Metadata: head.Metadata,
			CacheControl: head.CacheControl, ExpiresString: head.ExpiresString, StorageClass: head.StorageClass,
		}, err
	}
	return out, err
}

// sectionReadCloser liest einen Ausschnitt und schließt die Datei.
type sectionReadCloser struct {
	*io.SectionReader
	f *os.File
}

func (s sectionReadCloser) Close() error { return s.f.Close() }

func contentRange(start, length, size int64) *string {
	return aws.String(fmt.Sprintf("bytes %d-%d/%d", start, start+length-1, size))
}

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func headOutput(e layer.Entry) *s3.HeadObjectOutput {
	size := e.Size
	modified := e.Modified
	return &s3.HeadObjectOutput{
		AcceptRanges:       aws.String("bytes"),
		ContentLength:      &size,
		ETag:               aws.String(e.ETag),
		LastModified:       &modified,
		ContentType:        optional(e.ContentType),
		ContentEncoding:    optional(e.ContentEncoding),
		ContentDisposition: optional(e.ContentDisposition),
		ContentLanguage:    optional(e.ContentLanguage),
		CacheControl:       optional(e.CacheControl),
		ExpiresString:      optional(e.Expires),
		Metadata:           e.Metadata,
		StorageClass:       types.StorageClassStandard,
	}
}

func getOutput(e layer.Entry) *s3.GetObjectOutput {
	h := headOutput(e)
	return &s3.GetObjectOutput{
		AcceptRanges:       h.AcceptRanges,
		ContentLength:      h.ContentLength,
		ETag:               h.ETag,
		LastModified:       h.LastModified,
		ContentType:        h.ContentType,
		ContentEncoding:    h.ContentEncoding,
		ContentDisposition: h.ContentDisposition,
		ContentLanguage:    h.ContentLanguage,
		CacheControl:       h.CacheControl,
		ExpiresString:      h.ExpiresString,
		Metadata:           h.Metadata,
		StorageClass:       h.StorageClass,
	}
}
