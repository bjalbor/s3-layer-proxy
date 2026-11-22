// Package overlay implementiert das versitygw-Backend des S3 Layer Proxy:
// Lesezugriffe werden aus dem lokalen Layer oder – falls dort nichts liegt –
// aus der Quelle bedient; Schreibzugriffe landen ausschließlich im Layer.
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

	stop chan struct{}
	done chan struct{}
}

var _ backend.Backend = (*Backend)(nil)

// Options steuert das Backend.
type Options struct {
	// BucketCacheTTL: wie lange die Existenz eines Buckets gecacht wird (0 = kein Cache).
	BucketCacheTTL time.Duration
	// MultipartMaxAge: Multipart-Uploads, die länger laufen, werden entfernt (0 = nie).
	MultipartMaxAge time.Duration
}

// New erzeugt das Overlay-Backend und startet ggf. das Aufräumen verwaister
// Multipart-Uploads. Shutdown beendet es und schließt store.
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

// Shutdown wird von versitygw beim Beenden aufgerufen.
func (b *Backend) Shutdown() {
	close(b.stop)
	<-b.done
	_ = b.store.Close()
}

// cleanupLoop entfernt regelmäßig Multipart-Uploads, die älter als maxAge sind.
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
			log.Printf("aufräumen verwaister multipart-uploads: %v", err)
		} else if n > 0 {
			log.Printf("%d verwaiste multipart-uploads entfernt", n)
		}
		select {
		case <-b.stop:
			return
		case <-t.C:
		}
	}
}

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
