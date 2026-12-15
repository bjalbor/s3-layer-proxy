// Package source encapsulates access to the source. The Reader interface
// deliberately offers read operations only; in addition, the guard lets only
// GET and HEAD through at the HTTP level.
package source

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/versity/versitygw/s3err"

	"github.com/bjalbor/s3-layer-proxy/internal/config"
)

// Reader is the only access to the source. It must never be extended with
// write operations.
//
// Errors are mapped to s3err errors (NoSuchKey, NoSuchBucket, InvalidRange,
// PreconditionFailed, NotModified); all other errors are wrapped and reach
// the client as InternalError.
type Reader interface {
	ListBuckets(ctx context.Context) ([]types.Bucket, error)
	HeadBucket(ctx context.Context, bucket string) error
	HeadObject(ctx context.Context, in *s3.HeadObjectInput) (*s3.HeadObjectOutput, error)
	GetObject(ctx context.Context, in *s3.GetObjectInput) (*s3.GetObjectOutput, error)
	ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input) (*s3.ListObjectsV2Output, error)
}

type client struct {
	s3 *s3.Client
}

// NewTransport returns the HTTP transport to the source. It limits connection
// setup, TLS handshake and waiting for response headers so that a hanging
// source does not block requests forever. There is deliberately no limit for
// the body (large objects are streamed).
func NewTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DialContext = (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	t.TLSHandshakeTimeout = 10 * time.Second
	t.ResponseHeaderTimeout = 2 * time.Minute
	t.MaxIdleConnsPerHost = 64
	return t
}

// New creates a Reader. All HTTP requests go through guard.
func New(cfg config.Source, guard *Guard) Reader {
	c := s3.New(s3.Options{
		Region:       cfg.Region,
		BaseEndpoint: aws.String(cfg.Endpoint),
		UsePathStyle: cfg.PathStyle,
		Credentials:  credentials.NewStaticCredentialsProvider(cfg.AccessKey, cfg.SecretKey, ""),
		HTTPClient:   &http.Client{Transport: guard},
		// Do not enforce our own checksum validation for range requests and
		// pass-through; the client ensures integrity via ETag/checksums.
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
	})
	return &client{s3: c}
}

func (c *client) ListBuckets(ctx context.Context) ([]types.Bucket, error) {
	var out []types.Bucket
	p := s3.NewListBucketsPaginator(c.s3, &s3.ListBucketsInput{})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, mapError(err, s3err.ErrNoSuchBucket)
		}
		out = append(out, page.Buckets...)
	}
	return out, nil
}

func (c *client) HeadBucket(ctx context.Context, bucket string) error {
	_, err := c.s3.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(bucket)})
	return mapError(err, s3err.ErrNoSuchBucket)
}

func (c *client) HeadObject(ctx context.Context, in *s3.HeadObjectInput) (*s3.HeadObjectOutput, error) {
	out, err := c.s3.HeadObject(ctx, in)
	return out, mapError(err, s3err.ErrNoSuchKey)
}

func (c *client) GetObject(ctx context.Context, in *s3.GetObjectInput) (*s3.GetObjectOutput, error) {
	out, err := c.s3.GetObject(ctx, in)
	return out, mapError(err, s3err.ErrNoSuchKey)
}

func (c *client) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input) (*s3.ListObjectsV2Output, error) {
	out, err := c.s3.ListObjectsV2(ctx, in)
	return out, mapError(err, s3err.ErrNoSuchBucket)
}

// mapError maps errors of the source to s3err. notFound determines which
// error is returned for a 404 without a meaningful code.
func mapError(err error, notFound s3err.ErrorCode) error {
	if err == nil {
		return nil
	}
	var ae smithy.APIError
	if errors.As(err, &ae) {
		switch ae.ErrorCode() {
		case "NoSuchKey":
			return s3err.GetAPIError(s3err.ErrNoSuchKey)
		case "NoSuchBucket":
			return s3err.GetAPIError(s3err.ErrNoSuchBucket)
		case "InvalidRange":
			return s3err.GetAPIError(s3err.ErrInvalidRange)
		case "PreconditionFailed":
			return s3err.GetAPIError(s3err.ErrPreconditionFailed)
		case "NotModified":
			return s3err.GetAPIError(s3err.ErrNotModified)
		}
	}
	var re *awshttp.ResponseError
	if errors.As(err, &re) {
		switch re.HTTPStatusCode() {
		case http.StatusNotModified:
			return s3err.GetAPIError(s3err.ErrNotModified)
		case http.StatusNotFound:
			return s3err.GetAPIError(notFound)
		case http.StatusPreconditionFailed:
			return s3err.GetAPIError(s3err.ErrPreconditionFailed)
		case http.StatusRequestedRangeNotSatisfiable:
			return s3err.GetAPIError(s3err.ErrInvalidRange)
		}
	}
	return fmt.Errorf("source: %w", err)
}
