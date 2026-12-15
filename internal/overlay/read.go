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

	"github.com/bjalbor/s3-layer-proxy/internal/layer"
)

var (
	errNoSuchKey   = s3err.GetAPIError(s3err.ErrNoSuchKey)
	errNotModified = s3err.GetAPIError(s3err.ErrNotModified)
)

// Resolution on read: layer (live → layer, tombstone → NoSuchKey), otherwise source.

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
	start, length, valid, err := localRange(e, aws.ToString(in.Range), in.PartNumber)
	if err != nil {
		return nil, err
	}
	out.ContentLength = &length
	out.PartsCount = partsCount(e, in.PartNumber)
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
	start, length, valid, err := localRange(e, aws.ToString(in.Range), in.PartNumber)
	if err != nil {
		f.Close()
		return nil, err
	}
	out.ContentLength = &length
	out.PartsCount = partsCount(e, in.PartNumber)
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
		// A 304 repeats the descriptive headers of the object; versitygw
		// sets them only if an output is returned along with the error.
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

// GetObjectTagging: tags are not supported (not needed for Nextcloud, see
// CLAUDE.md); for existing objects an empty tag set is returned. The aws cli
// queries the tags before multipart copies (from 8 MiB) and on "s3 mv" and
// aborts without an answer.
func (b *Backend) GetObjectTagging(ctx context.Context, bucket, key, versionID string) (map[string]string, error) {
	if versionID != "" {
		return nil, s3err.GetAPIError(s3err.ErrNotImplemented)
	}
	if _, err := b.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)}); err != nil {
		return nil, err
	}
	return map[string]string{}, nil
}

// localRange determines the section of a layer object to return from the
// Range header or partNumber (for objects from multipart uploads the
// respective part, otherwise only part 1 = whole object is valid).
func localRange(e layer.Entry, rng string, partNumber *int32) (start, length int64, ranged bool, err error) {
	if partNumber == nil || *partNumber <= 0 {
		return backend.ParseObjectRange(e.Size, rng)
	}
	if rng != "" {
		return 0, 0, false, s3err.GetAPIError(s3err.ErrInvalidRequest)
	}
	pn := int(*partNumber)
	if len(e.PartSizes) == 0 {
		if pn != 1 {
			return 0, 0, false, s3err.GetAPIError(s3err.ErrInvalidPartNumberRange)
		}
		return 0, e.Size, false, nil
	}
	if pn > len(e.PartSizes) {
		return 0, 0, false, s3err.GetAPIError(s3err.ErrInvalidPartNumberRange)
	}
	for _, sz := range e.PartSizes[:pn-1] {
		start += sz
	}
	return start, e.PartSizes[pn-1], true, nil
}

func partsCount(e layer.Entry, partNumber *int32) *int32 {
	if partNumber == nil || len(e.PartSizes) == 0 {
		return nil
	}
	return aws.Int32(int32(len(e.PartSizes)))
}

// sectionReadCloser reads a section and closes the file.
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
