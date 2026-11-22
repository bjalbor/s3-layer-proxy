// Package overlay implementiert das versitygw-Backend des S3 Layer Proxy:
// Lesezugriffe werden aus dem lokalen Layer oder – falls dort nichts liegt –
// aus der Quelle bedient; Schreibzugriffe landen ausschließlich im Layer.
package overlay

import (
	"context"
	"sort"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/versity/versitygw/backend"
	"github.com/versity/versitygw/s3err"
	"github.com/versity/versitygw/s3response"

	"s3-layer-proxy/internal/layer"
	"s3-layer-proxy/internal/source"
)

// Backend implementiert backend.Backend. Nicht unterstützte Operationen
// liefern über BackendUnsupported NotImplemented.
type Backend struct {
	backend.BackendUnsupported
	src     source.Reader
	store   *layer.Store
	buckets *bucketCache
	now     func() time.Time
}

var _ backend.Backend = (*Backend)(nil)

// New erzeugt das Overlay-Backend. Shutdown schließt store.
func New(src source.Reader, store *layer.Store, bucketCacheTTL time.Duration) *Backend {
	return &Backend{
		src:     src,
		store:   store,
		buckets: newBucketCache(src, bucketCacheTTL),
		now:     func() time.Time { return time.Now().UTC().Truncate(time.Second) },
	}
}

func (b *Backend) String() string { return "s3-layer-proxy" }

// Shutdown wird von versitygw beim Beenden aufgerufen.
func (b *Backend) Shutdown() { _ = b.store.Close() }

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

// GetBucketAcl wird von versitygw bei jedem Request auf einen Bucket aufgerufen
// (auch vor Schreibzugriffen); damit ist die Bucket-Existenz in der Quelle für
// alle Objektoperationen bereits geprüft. Eine leere ACL bedeutet: Owner ist
// der Root-Account.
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
