package overlay

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/versity/versitygw/s3err"

	"s3-layer-proxy/internal/source"
)

// bucketCache merkt sich kurzzeitig, ob ein Bucket in der Quelle existiert.
// versitygw ruft GetBucketAcl bei jedem Request auf; ohne Cache würde jeder
// Request einen zusätzlichen HEAD an die Quelle auslösen.
type bucketCache struct {
	src source.Reader
	ttl time.Duration
	now func() time.Time

	mu      sync.Mutex
	entries map[string]bucketEntry
}

type bucketEntry struct {
	exists bool
	until  time.Time
}

func newBucketCache(src source.Reader, ttl time.Duration) *bucketCache {
	return &bucketCache{src: src, ttl: ttl, now: time.Now, entries: map[string]bucketEntry{}}
}

var errNoSuchBucket = s3err.GetAPIError(s3err.ErrNoSuchBucket)

// check liefert nil, wenn der Bucket existiert, sonst NoSuchBucket oder den
// Fehler der Quelle. Nur eindeutige Antworten (existiert/existiert nicht)
// werden gecacht.
func (c *bucketCache) check(ctx context.Context, bucket string) error {
	now := c.now()
	c.mu.Lock()
	e, ok := c.entries[bucket]
	c.mu.Unlock()
	if ok && now.Before(e.until) {
		if e.exists {
			return nil
		}
		return errNoSuchBucket
	}

	err := c.src.HeadBucket(ctx, bucket)
	switch {
	case err == nil:
		c.store(bucket, true, now)
		return nil
	case errors.Is(err, errNoSuchBucket):
		c.store(bucket, false, now)
		return errNoSuchBucket
	default:
		return err
	}
}

func (c *bucketCache) store(bucket string, exists bool, now time.Time) {
	if c.ttl <= 0 {
		return
	}
	c.mu.Lock()
	c.entries[bucket] = bucketEntry{exists: exists, until: now.Add(c.ttl)}
	c.mu.Unlock()
}
