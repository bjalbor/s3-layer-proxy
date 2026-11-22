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

// fakeSource ist ein minimaler source.Reader für Unit-Tests.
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
	return nil, errors.New("nicht implementiert")
}
func (f *fakeSource) GetObject(context.Context, *s3.GetObjectInput) (*s3.GetObjectOutput, error) {
	return nil, errors.New("nicht implementiert")
}
func (f *fakeSource) ListObjectsV2(context.Context, *s3.ListObjectsV2Input) (*s3.ListObjectsV2Output, error) {
	return nil, errors.New("nicht implementiert")
}

func TestBucketCache(t *testing.T) {
	ctx := context.Background()
	src := &fakeSource{buckets: map[string]bool{"da": true}}
	c := newBucketCache(src, time.Minute)
	now := time.Unix(1000, 0)
	c.now = func() time.Time { return now }

	for i := 0; i < 3; i++ {
		if err := c.check(ctx, "da"); err != nil {
			t.Fatalf("Bucket sollte existieren: %v", err)
		}
		if err := c.check(ctx, "weg"); !errors.Is(err, s3err.GetAPIError(s3err.ErrNoSuchBucket)) {
			t.Fatalf("NoSuchBucket erwartet: %v", err)
		}
	}
	if src.headCalls != 2 {
		t.Errorf("erwartet 2 HEADs dank Cache, waren %d", src.headCalls)
	}

	now = now.Add(2 * time.Minute) // TTL abgelaufen
	_ = c.check(ctx, "da")
	if src.headCalls != 3 {
		t.Errorf("nach TTL-Ablauf erneuter HEAD erwartet, waren %d", src.headCalls)
	}
}

func TestBucketCacheDoesNotCacheErrors(t *testing.T) {
	ctx := context.Background()
	src := &fakeSource{headErr: errors.New("quelle nicht erreichbar")}
	c := newBucketCache(src, time.Minute)
	for i := 0; i < 2; i++ {
		if err := c.check(ctx, "x"); err == nil || errors.Is(err, s3err.GetAPIError(s3err.ErrNoSuchBucket)) {
			t.Fatalf("Fehler der Quelle erwartet, bekommen %v", err)
		}
	}
	if src.headCalls != 2 {
		t.Errorf("Fehler dürfen nicht gecacht werden; HEADs: %d", src.headCalls)
	}
}
