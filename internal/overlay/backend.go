// Package overlay implementiert das versitygw-Backend des S3 Layer Proxy:
// Lesezugriffe werden aus dem lokalen Layer oder – falls dort nichts liegt –
// aus der Quelle bedient; Schreibzugriffe landen ausschließlich im Layer.
//
// Meilenstein 1: nur lesendes Durchreichen an die Quelle.
package overlay

import (
	"context"
	"errors"
	"sort"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/versity/versitygw/backend"
	"github.com/versity/versitygw/s3err"
	"github.com/versity/versitygw/s3response"

	"s3-layer-proxy/internal/source"
)

// Backend implementiert backend.Backend. Nicht unterstützte Operationen
// liefern über BackendUnsupported NotImplemented.
type Backend struct {
	backend.BackendUnsupported
	src     source.Reader
	buckets *bucketCache
}

var _ backend.Backend = (*Backend)(nil)

// New erzeugt das Overlay-Backend.
func New(src source.Reader, bucketCacheTTL time.Duration) *Backend {
	return &Backend{src: src, buckets: newBucketCache(src, bucketCacheTTL)}
}

func (b *Backend) String() string { return "s3-layer-proxy" }
func (b *Backend) Shutdown()      {}

// --- Buckets (1:1 aus der Quelle) ---

func (b *Backend) ListBuckets(ctx context.Context, in s3response.ListBucketsInput) (s3response.ListAllMyBucketsResult, error) {
	list, err := b.src.ListBuckets(ctx)
	if err != nil {
		return s3response.ListAllMyBucketsResult{}, err
	}
	res := s3response.ListAllMyBucketsResult{Owner: s3response.CanonicalUser{ID: in.Owner}}
	for _, bk := range list {
		res.Buckets.Bucket = append(res.Buckets.Bucket, s3response.ListAllMyBucketsEntry{
			Name: aws.ToString(bk.Name), CreationDate: aws.ToTime(bk.CreationDate)})
	}
	sort.Slice(res.Buckets.Bucket, func(i, j int) bool { return res.Buckets.Bucket[i].Name < res.Buckets.Bucket[j].Name })
	return res, nil
}

func (b *Backend) HeadBucket(ctx context.Context, in *s3.HeadBucketInput) (*s3.HeadBucketOutput, error) {
	if err := b.buckets.check(ctx, aws.ToString(in.Bucket)); err != nil {
		return nil, err
	}
	return &s3.HeadBucketOutput{}, nil
}

// GetBucketAcl wird von versitygw bei jedem Request aufgerufen. Eine leere ACL
// bedeutet: Owner ist der Root-Account.
func (b *Backend) GetBucketAcl(ctx context.Context, in *s3.GetBucketAclInput) ([]byte, error) {
	return nil, b.buckets.check(ctx, aws.ToString(in.Bucket))
}

// --- Neutrale Bucket-Konfiguration ---
// versitygw fragt diese bei Schreib-/Löschzugriffen ab und erwartet
// "nicht konfiguriert"; BackendUnsupported würde mit 501 abbrechen.

func (b *Backend) GetObjectLockConfiguration(context.Context, string) ([]byte, error) {
	return nil, s3err.GetAPIError(s3err.ErrObjectLockConfigurationNotFound)
}

func (b *Backend) GetBucketVersioning(context.Context, string) (s3response.GetBucketVersioningOutput, error) {
	return s3response.GetBucketVersioningOutput{}, nil
}

func (b *Backend) GetBucketPolicy(context.Context, string) ([]byte, error) {
	return nil, s3err.GetAPIError(s3err.ErrNoSuchBucketPolicy)
}

func (b *Backend) GetBucketCors(context.Context, string) ([]byte, error) {
	return nil, s3err.GetAPIError(s3err.ErrNoSuchCORSConfiguration)
}

// --- Objekte lesen ---

func (b *Backend) HeadObject(ctx context.Context, in *s3.HeadObjectInput) (*s3.HeadObjectOutput, error) {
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

func (b *Backend) GetObject(ctx context.Context, in *s3.GetObjectInput) (*s3.GetObjectOutput, error) {
	out, err := b.src.GetObject(ctx, &s3.GetObjectInput{
		Bucket:            in.Bucket,
		Key:               in.Key,
		Range:             nonEmpty(in.Range),
		PartNumber:        in.PartNumber,
		IfMatch:           nonEmpty(in.IfMatch),
		IfNoneMatch:       nonEmpty(in.IfNoneMatch),
		IfModifiedSince:   in.IfModifiedSince,
		IfUnmodifiedSince: in.IfUnmodifiedSince,
	})
	if errors.Is(err, s3err.GetAPIError(s3err.ErrNotModified)) {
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

// --- Listing (Meilenstein 1: Durchreichen; der Merge mit dem Layer folgt) ---

func (b *Backend) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input) (s3response.ListObjectsV2Result, error) {
	out, err := b.src.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
		Bucket:            in.Bucket,
		Prefix:            nonEmpty(in.Prefix),
		Delimiter:         nonEmpty(in.Delimiter),
		MaxKeys:           in.MaxKeys,
		ContinuationToken: nonEmpty(in.ContinuationToken),
		StartAfter:        nonEmpty(in.StartAfter),
	})
	if err != nil {
		return s3response.ListObjectsV2Result{}, err
	}
	return s3response.ListObjectsV2Result{
		Name:                  in.Bucket,
		Prefix:                in.Prefix,
		Delimiter:             in.Delimiter,
		StartAfter:            in.StartAfter,
		ContinuationToken:     in.ContinuationToken,
		NextContinuationToken: out.NextContinuationToken,
		MaxKeys:               out.MaxKeys,
		KeyCount:              out.KeyCount,
		IsTruncated:           out.IsTruncated,
		Contents:              convertObjects(out.Contents),
		CommonPrefixes:        out.CommonPrefixes,
	}, nil
}

// ListObjects (v1) wird auf ListObjectsV2 der Quelle abgebildet (Marker = StartAfter).
func (b *Backend) ListObjects(ctx context.Context, in *s3.ListObjectsInput) (s3response.ListObjectsResult, error) {
	out, err := b.src.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
		Bucket:     in.Bucket,
		Prefix:     nonEmpty(in.Prefix),
		Delimiter:  nonEmpty(in.Delimiter),
		MaxKeys:    in.MaxKeys,
		StartAfter: nonEmpty(in.Marker),
	})
	if err != nil {
		return s3response.ListObjectsResult{}, err
	}
	res := s3response.ListObjectsResult{
		Name:           in.Bucket,
		Prefix:         in.Prefix,
		Marker:         in.Marker,
		Delimiter:      in.Delimiter,
		MaxKeys:        out.MaxKeys,
		IsTruncated:    out.IsTruncated,
		Contents:       convertObjects(out.Contents),
		CommonPrefixes: out.CommonPrefixes,
	}
	if aws.ToBool(out.IsTruncated) {
		res.NextMarker = aws.String(lastEntry(res.Contents, res.CommonPrefixes))
	}
	return res, nil
}
