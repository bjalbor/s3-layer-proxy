//go:build integration

package integration

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"reflect"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
)

func getBytes(t *testing.T, c *s3.Client, key string, rng *string) ([]byte, error) {
	t.Helper()
	out, err := c.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), Range: rng})
	if err != nil {
		return nil, err
	}
	defer out.Body.Close()
	return io.ReadAll(out.Body)
}

func requireCode(t *testing.T, err error, code string) {
	t.Helper()
	var ae smithy.APIError
	if !errors.As(err, &ae) || ae.ErrorCode() != code {
		t.Fatalf("Fehlercode %q erwartet, bekommen: %v", code, err)
	}
}

func requireStatus(t *testing.T, err error, status int) {
	t.Helper()
	var re *awshttp.ResponseError
	if !errors.As(err, &re) || re.HTTPStatusCode() != status {
		t.Fatalf("HTTP-Status %d erwartet, bekommen: %v", status, err)
	}
}

func TestAuthRejected(t *testing.T) {
	ctx := context.Background()
	_, err := newClient(proxyEndpoint, proxyAK, "falsch").ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(bucket)})
	requireCode(t, err, "SignatureDoesNotMatch")
	_, err = newClient(proxyEndpoint, "unbekannt", proxySK).ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(bucket)})
	requireCode(t, err, "InvalidAccessKeyId")
	// Die Zugangsdaten der Quelle gelten am Proxy nicht.
	_, err = newClient(proxyEndpoint, srcAK, srcSK).ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(bucket)})
	requireCode(t, err, "InvalidAccessKeyId")
}

func TestListBuckets(t *testing.T) {
	out, err := proxyClient().ListBuckets(context.Background(), &s3.ListBucketsInput{})
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range out.Buckets {
		if aws.ToString(b.Name) == bucket {
			return
		}
	}
	t.Fatalf("Bucket %q fehlt in %v", bucket, out.Buckets)
}

// Szenario: Datei existiert nur in der Quelle -> wird aus der Quelle geliefert.
func TestGetFromSource(t *testing.T) {
	c := proxyClient()
	for k, want := range seeded {
		got, err := getBytes(t, c, k, nil)
		if err != nil {
			t.Fatalf("%s: %v", k, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("%s: Inhalt weicht ab (%d vs %d Bytes)", k, len(got), len(want))
		}
	}
}

// Szenario: Datei existiert nirgends -> Fehlermeldung.
func TestGetMissing(t *testing.T) {
	_, err := getBytes(t, proxyClient(), "gibt/es/nicht", nil)
	requireCode(t, err, "NoSuchKey")

	_, err = proxyClient().GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("kein-bucket"), Key: aws.String("x")})
	requireCode(t, err, "NoSuchBucket")
}

func TestRange(t *testing.T) {
	c := proxyClient()
	big := seeded["gross/12mib.bin"]
	cases := map[string][]byte{
		"bytes=0-0":              big[:1],
		"bytes=1000-1999":        big[1000:2000],
		"bytes=-100":             big[len(big)-100:],
		"bytes=12582900-":        big[12582900:],
		"bytes=5000000-99999999": big[5000000:],
	}
	for rng, want := range cases {
		got, err := getBytes(t, c, "gross/12mib.bin", aws.String(rng))
		if err != nil {
			t.Fatalf("%s: %v", rng, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("%s: %d Bytes statt %d", rng, len(got), len(want))
		}
	}
	_, err := getBytes(t, c, "root.txt", aws.String("bytes=99999999-"))
	requireCode(t, err, "InvalidRange")
}

func TestHeadObject(t *testing.T) {
	out, err := proxyClient().HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String("root.txt")})
	if err != nil {
		t.Fatal(err)
	}
	if aws.ToInt64(out.ContentLength) != int64(len(seeded["root.txt"])) {
		t.Errorf("ContentLength %d, erwartet %d", aws.ToInt64(out.ContentLength), len(seeded["root.txt"]))
	}
	if aws.ToString(out.ContentType) != "text/plain" || out.Metadata["herkunft"] != "quelle" {
		t.Errorf("Content-Type/Metadaten fehlen: %q %v", aws.ToString(out.ContentType), out.Metadata)
	}
	_, err = proxyClient().HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String("fehlt")})
	requireStatus(t, err, http.StatusNotFound)
}

func TestConditionalGet(t *testing.T) {
	ctx := context.Background()
	c := proxyClient()
	head, err := c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String("root.txt")})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String("root.txt"), IfNoneMatch: head.ETag})
	requireStatus(t, err, http.StatusNotModified)
	_, err = c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String("root.txt"), IfMatch: aws.String(`"falsch"`)})
	requireCode(t, err, "PreconditionFailed")
	out, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String("root.txt"), IfMatch: head.ETag})
	if err != nil {
		t.Fatalf("If-Match mit passendem ETag: %v", err)
	}
	out.Body.Close()
}

// listing sammelt alle Keys und CommonPrefixes über alle Seiten.
type listing struct {
	Keys     []string
	Prefixes []string
	Pages    int
}

func listV2(t *testing.T, c *s3.Client, prefix, delim string, maxKeys int32) listing {
	t.Helper()
	var l listing
	in := &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(prefix), Delimiter: aws.String(delim)}
	if maxKeys > 0 {
		in.MaxKeys = aws.Int32(maxKeys)
	}
	p := s3.NewListObjectsV2Paginator(c, in)
	for p.HasMorePages() {
		page, err := p.NextPage(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		l.Pages++
		for _, o := range page.Contents {
			l.Keys = append(l.Keys, aws.ToString(o.Key))
		}
		for _, cp := range page.CommonPrefixes {
			l.Prefixes = append(l.Prefixes, aws.ToString(cp.Prefix))
		}
	}
	return l
}

func listV1(t *testing.T, c *s3.Client, prefix, delim string, maxKeys int32) listing {
	t.Helper()
	var l listing
	marker := ""
	for {
		in := &s3.ListObjectsInput{Bucket: aws.String(bucket), Prefix: aws.String(prefix), Delimiter: aws.String(delim), Marker: aws.String(marker)}
		if maxKeys > 0 {
			in.MaxKeys = aws.Int32(maxKeys)
		}
		page, err := c.ListObjects(context.Background(), in)
		if err != nil {
			t.Fatal(err)
		}
		l.Pages++
		for _, o := range page.Contents {
			l.Keys = append(l.Keys, aws.ToString(o.Key))
			marker = aws.ToString(o.Key)
		}
		for _, cp := range page.CommonPrefixes {
			l.Prefixes = append(l.Prefixes, aws.ToString(cp.Prefix))
		}
		if !aws.ToBool(page.IsTruncated) {
			return l
		}
		if page.NextMarker != nil {
			marker = *page.NextMarker
		}
		if l.Pages > 1000 {
			t.Fatal("Pagination endet nicht")
		}
	}
}

var listCases = []struct {
	name, prefix, delim string
	maxKeys             int32
}{
	{"alles", "", "", 0},
	{"delimiter", "", "/", 0},
	{"prefix", "a/", "", 0},
	{"prefix+delimiter", "c/", "/", 0},
	{"pagination", "", "", 4},
	{"pagination+delimiter", "", "/", 2},
	{"sonderzeichen", "sonder/", "", 0},
}

// Solange der Layer leer ist, muss das Listing des Proxys dem der Quelle entsprechen.
func TestListObjectsV2MatchesSource(t *testing.T) {
	for _, tc := range listCases {
		t.Run(tc.name, func(t *testing.T) {
			want := listV2(t, srcAdmin, tc.prefix, tc.delim, tc.maxKeys)
			got := listV2(t, proxyClient(), tc.prefix, tc.delim, tc.maxKeys)
			if !reflect.DeepEqual(got.Keys, want.Keys) || !reflect.DeepEqual(got.Prefixes, want.Prefixes) {
				t.Fatalf("Listing weicht ab:\nProxy:  %+v\nQuelle: %+v", got, want)
			}
		})
	}
}

func TestListObjectsV1MatchesSource(t *testing.T) {
	for _, tc := range listCases {
		t.Run(tc.name, func(t *testing.T) {
			want := listV2(t, srcAdmin, tc.prefix, tc.delim, 0)
			got := listV1(t, proxyClient(), tc.prefix, tc.delim, tc.maxKeys)
			if !reflect.DeepEqual(got.Keys, want.Keys) || !reflect.DeepEqual(got.Prefixes, want.Prefixes) {
				t.Fatalf("Listing weicht ab:\nProxy:  %+v\nQuelle: %+v", got, want)
			}
		})
	}
}

// Meilenstein 1: Schreibzugriffe sind noch nicht implementiert und dürfen die
// Quelle keinesfalls erreichen (zusätzlich in TestMain geprüft).
func TestWriteNotYetImplemented(t *testing.T) {
	_, err := proxyClient().PutObject(context.Background(), &s3.PutObjectInput{
		Bucket: aws.String(bucket), Key: aws.String("a/datei-00.bin"), Body: bytes.NewReader([]byte("x"))})
	requireCode(t, err, "NotImplemented")
	_, err = proxyClient().DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String("root.txt")})
	requireCode(t, err, "NotImplemented")
}
