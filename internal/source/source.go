// Package source kapselt den Zugriff auf die Quelle. Das Interface Reader bietet
// bewusst ausschließlich lesende Operationen an; zusätzlich lässt der Guard auf
// HTTP-Ebene nur GET und HEAD durch.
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

	"s3-layer-proxy/internal/config"
)

// Reader ist der einzige Zugang zur Quelle. Er darf nie um schreibende
// Operationen erweitert werden.
//
// Fehler werden auf s3err-Fehler abgebildet (NoSuchKey, NoSuchBucket,
// InvalidRange, PreconditionFailed, NotModified); alle übrigen Fehler werden
// gewrappt und landen beim Client als InternalError.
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

// NewTransport liefert den HTTP-Transport zur Quelle. Er begrenzt Verbindungs-
// aufbau, TLS-Handshake und das Warten auf Antwort-Header, damit eine hängende
// Quelle keine Requests endlos blockiert. Für den Body gibt es bewusst kein
// Limit (große Objekte werden gestreamt).
func NewTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DialContext = (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	t.TLSHandshakeTimeout = 10 * time.Second
	t.ResponseHeaderTimeout = 2 * time.Minute
	t.MaxIdleConnsPerHost = 64
	return t
}

// New erzeugt einen Reader. Alle HTTP-Requests laufen über guard.
func New(cfg config.Source, guard *Guard) Reader {
	c := s3.New(s3.Options{
		Region:       cfg.Region,
		BaseEndpoint: aws.String(cfg.Endpoint),
		UsePathStyle: cfg.PathStyle,
		Credentials:  credentials.NewStaticCredentialsProvider(cfg.AccessKey, cfg.SecretKey, ""),
		HTTPClient:   &http.Client{Transport: guard},
		// Bei Range-Requests und Durchreichen keine eigene Checksummenprüfung
		// erzwingen; die Integrität sichert der Client über ETag/Checksummen.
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

// mapError bildet Fehler der Quelle auf s3err ab. notFound bestimmt, welcher
// Fehler bei einem 404 ohne aussagekräftigen Code geliefert wird.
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
	return fmt.Errorf("quelle: %w", err)
}
