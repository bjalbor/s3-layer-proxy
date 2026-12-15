package overlay

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/versity/versitygw/s3err"
)

// fakeSource is a minimal source.Reader for unit tests.
type fakeSource struct {
	buckets   map[string]bool
	headCalls int
	headErr   error
}

func (f *fakeSource) ListBuckets(context.Context) ([]types.Bucket, error) { return nil, nil }
func (f *fakeSource) HeadBucket(_ context.Context, b string) error {
	f.headCalls++
	if f.headErr != nil {
		return f.headErr
	}
	if !f.buckets[b] {
		return s3err.GetAPIError(s3err.ErrNoSuchBucket)
	}
	return nil
}
func (f *fakeSource) HeadObject(context.Context, *s3.HeadObjectInput) (*s3.HeadObjectOutput, error) {
	return nil, errors.New("not implemented")
}
func (f *fakeSource) GetObject(context.Context, *s3.GetObjectInput) (*s3.GetObjectOutput, error) {
	return nil, errors.New("not implemented")
}
func (f *fakeSource) ListObjectsV2(context.Context, *s3.ListObjectsV2Input) (*s3.ListObjectsV2Output, error) {
	return nil, errors.New("not implemented")
}

func TestBucketCache(t *testing.T) {
	ctx := context.Background()
	src := &fakeSource{buckets: map[string]bool{"da": true}}
	c := newBucketCache(src, time.Minute)
	now := time.Unix(1000, 0)
	c.now = func() time.Time { return now }

	for i := 0; i < 3; i++ {
		if err := c.check(ctx, "da"); err != nil {
			t.Fatalf("bucket should exist: %v", err)
		}
		if err := c.check(ctx, "gone"); !errors.Is(err, s3err.GetAPIError(s3err.ErrNoSuchBucket)) {
			t.Fatalf("expected NoSuchBucket: %v", err)
		}
	}
	if src.headCalls != 2 {
		t.Errorf("expected 2 HEADs thanks to the cache, got %d", src.headCalls)
	}

	now = now.Add(2 * time.Minute) // TTL expired
	_ = c.check(ctx, "da")
	if src.headCalls != 3 {
		t.Errorf("expected another HEAD after TTL expiry, got %d", src.headCalls)
	}
}

func TestBucketCacheDoesNotCacheErrors(t *testing.T) {
	ctx := context.Background()
	src := &fakeSource{headErr: errors.New("source unreachable")}
	c := newBucketCache(src, time.Minute)
	for i := 0; i < 2; i++ {
		if err := c.check(ctx, "x"); err == nil || errors.Is(err, s3err.GetAPIError(s3err.ErrNoSuchBucket)) {
			t.Fatalf("expected the source error, got %v", err)
		}
	}
	if src.headCalls != 2 {
		t.Errorf("errors must not be cached; HEADs: %d", src.headCalls)
	}
}
