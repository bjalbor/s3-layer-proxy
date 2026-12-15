// Package overlay implements the versitygw backend of the S3 Layer Proxy:
// reads are served from the local layer or – if nothing is there – from the
// source; writes go exclusively to the layer.
package overlay

import (
	"context"
	"log"
	"sort"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/versity/versitygw/backend"
	"github.com/versity/versitygw/s3err"
	"github.com/versity/versitygw/s3response"

	"github.com/bjalbor/s3-layer-proxy/internal/layer"
	"github.com/bjalbor/s3-layer-proxy/internal/source"
)

// Backend implements backend.Backend. Unsupported operations return
// NotImplemented via BackendUnsupported.
type Backend struct {
	backend.BackendUnsupported
	src     source.Reader
	store   *layer.Store
	buckets *bucketCache
	now     func() time.Time

	stop chan struct{}
	done chan struct{}
}

var _ backend.Backend = (*Backend)(nil)

// Options control the backend.
type Options struct {
	// BucketCacheTTL: how long the existence of a bucket is cached (0 = no cache).
	BucketCacheTTL time.Duration
	// MultipartMaxAge: multipart uploads pending longer than this are removed (0 = never).
	MultipartMaxAge time.Duration
}

// New creates the overlay backend and, if configured, starts cleaning up
// orphaned multipart uploads. Shutdown stops it and closes store.
func New(src source.Reader, store *layer.Store, opts Options) *Backend {
	b := &Backend{
		src:     src,
		store:   store,
		buckets: newBucketCache(src, opts.BucketCacheTTL),
		now:     func() time.Time { return time.Now().UTC().Truncate(time.Second) },
		stop:    make(chan struct{}),
		done:    make(chan struct{}),
	}
	go b.cleanupLoop(opts.MultipartMaxAge)
	return b
}

func (b *Backend) String() string { return "s3-layer-proxy" }

// Shutdown is called by versitygw on exit.
func (b *Backend) Shutdown() {
	close(b.stop)
	<-b.done
	_ = b.store.Close()
}

// cleanupLoop periodically removes multipart uploads older than maxAge.
func (b *Backend) cleanupLoop(maxAge time.Duration) {
	defer close(b.done)
	if maxAge <= 0 {
		<-b.stop
		return
	}
	interval := min(max(maxAge/4, time.Minute), time.Hour)
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if n, err := b.store.CleanupUploads(time.Now().Add(-maxAge)); err != nil {
			log.Printf("cleaning up orphaned multipart uploads: %v", err)
		} else if n > 0 {
			log.Printf("removed %d orphaned multipart uploads", n)
		}
		select {
		case <-b.stop:
			return
		case <-t.C:
		}
	}
}

// --- Buckets (1:1 from the source) ---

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

// GetBucketAcl is called by versitygw on every request to a bucket (also
// before writes); this already verifies that the bucket exists in the source
// for all object operations. An empty ACL means: the owner is the root
// account.
func (b *Backend) GetBucketAcl(ctx context.Context, in *s3.GetBucketAclInput) ([]byte, error) {
	return nil, b.buckets.check(ctx, aws.ToString(in.Bucket))
}

// --- Neutral bucket configuration ---
// versitygw queries these on writes/deletes and expects "not configured";
// BackendUnsupported would abort with 501.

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
