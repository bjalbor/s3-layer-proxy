//go:build integration

package integration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"net/http"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/minio/minio-go/v7"
	miniocreds "github.com/minio/minio-go/v7/pkg/credentials"
)

// Write tests run against the bucket "overlay".

func wput(t *testing.T, key string, data []byte) *s3.PutObjectOutput {
	t.Helper()
	out, err := proxyClient().PutObject(context.Background(), &s3.PutObjectInput{
		Bucket: aws.String(wbucket), Key: aws.String(key), Body: bytes.NewReader(data)})
	if err != nil {
		t.Fatalf("put %s: %v", key, err)
	}
	return out
}

func wget(t *testing.T, c *s3.Client, key string) ([]byte, error) {
	t.Helper()
	out, err := c.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String(wbucket), Key: aws.String(key)})
	if err != nil {
		return nil, err
	}
	defer out.Body.Close()
	return io.ReadAll(out.Body)
}

func wdelete(t *testing.T, key string) {
	t.Helper()
	if _, err := proxyClient().DeleteObject(context.Background(), &s3.DeleteObjectInput{
		Bucket: aws.String(wbucket), Key: aws.String(key)}); err != nil {
		t.Fatalf("delete %s: %v", key, err)
	}
}

// requireSourceUnchanged checks directly in the source that key is unchanged.
func requireSourceUnchanged(t *testing.T, key string) {
	t.Helper()
	got, err := wget(t, srcAdmin, key)
	if err != nil {
		t.Fatalf("source %s: %v", key, err)
	}
	if !bytes.Equal(got, wseeded[key]) {
		t.Fatalf("source %s was modified", key)
	}
}

// Scenario c: a file that does not exist in the source is written locally
// and then served from the layer.
func TestWriteNewObject(t *testing.T) {
	data := randBytes(100_000)
	out := wput(t, "new/c.bin", data)
	got, err := wget(t, proxyClient(), "new/c.bin")
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("content differs: %v", err)
	}
	head, err := proxyClient().HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(wbucket), Key: aws.String("new/c.bin")})
	if err != nil || aws.ToString(head.ETag) != aws.ToString(out.ETag) || aws.ToInt64(head.ContentLength) != int64(len(data)) {
		t.Fatalf("HEAD does not match: %+v %v", head, err)
	}
	// The object does not exist in the source.
	_, err = srcAdmin.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(wbucket), Key: aws.String("new/c.bin")})
	requireStatus(t, err, http.StatusNotFound)
}

// Scenario d: a file that exists in the source is overwritten; the proxy
// serves the new version, the source keeps the old one.
func TestOverwriteSourceObject(t *testing.T) {
	key := "a/file-01.bin"
	data := []byte("new version from the layer")
	wput(t, key, data)
	got, err := wget(t, proxyClient(), key)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("proxy does not serve the new version: %q %v", got, err)
	}
	requireSourceUnchanged(t, key)
}

func TestMetadataAndContentType(t *testing.T) {
	ctx := context.Background()
	_, err := proxyClient().PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(wbucket), Key: aws.String("meta/x.json"), Body: bytes.NewReader([]byte("{}")),
		ContentType: aws.String("application/json"), CacheControl: aws.String("no-cache"),
		ContentDisposition: aws.String(`attachment; filename="x.json"`),
		Metadata:           map[string]string{"project": "s3lp", "stage": "2"},
	})
	if err != nil {
		t.Fatal(err)
	}
	head, err := proxyClient().HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(wbucket), Key: aws.String("meta/x.json")})
	if err != nil {
		t.Fatal(err)
	}
	if aws.ToString(head.ContentType) != "application/json" || aws.ToString(head.CacheControl) != "no-cache" ||
		aws.ToString(head.ContentDisposition) != `attachment; filename="x.json"` ||
		head.Metadata["project"] != "s3lp" || head.Metadata["stage"] != "2" {
		t.Fatalf("metadata not stored: %+v", head)
	}
}

func TestLocalRangeAndConditional(t *testing.T) {
	ctx := context.Background()
	c := proxyClient()
	data := randBytes(1 << 20)
	out := wput(t, "local/range.bin", data)

	r, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(wbucket), Key: aws.String("local/range.bin"), Range: aws.String("bytes=1000-1999")})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(r.Body)
	r.Body.Close()
	if !bytes.Equal(got, data[1000:2000]) || aws.ToString(r.ContentRange) != "bytes 1000-1999/1048576" {
		t.Fatalf("wrong range: %d bytes, Content-Range %q", len(got), aws.ToString(r.ContentRange))
	}
	_, err = c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(wbucket), Key: aws.String("local/range.bin"), Range: aws.String("bytes=99999999-")})
	requireCode(t, err, "InvalidRange")

	_, err = c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(wbucket), Key: aws.String("local/range.bin"), IfNoneMatch: out.ETag})
	requireStatus(t, err, http.StatusNotModified)
	_, err = c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(wbucket), Key: aws.String("local/range.bin"), IfMatch: aws.String(`"wrong"`)})
	requireCode(t, err, "PreconditionFailed")
}

// Deleting a source object: a tombstone hides it, the source stays unchanged,
// a new PUT makes it visible again.
func TestDeleteSourceObject(t *testing.T) {
	ctx := context.Background()
	key := "b/file-02.bin"
	wdelete(t, key)

	_, err := wget(t, proxyClient(), key)
	requireCode(t, err, "NoSuchKey")
	_, err = proxyClient().HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(wbucket), Key: aws.String(key)})
	requireStatus(t, err, http.StatusNotFound)
	requireSourceUnchanged(t, key)

	wdelete(t, key) // deleting again succeeds

	data := []byte("back again")
	wput(t, key, data)
	got, err := wget(t, proxyClient(), key)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("after new PUT: %q %v", got, err)
	}
	requireSourceUnchanged(t, key)
}

// Deleting an overwritten source object must not make the source version
// visible again.
func TestDeleteOverwrittenSourceObject(t *testing.T) {
	key := "b/file-03.bin"
	wput(t, key, []byte("local"))
	wdelete(t, key)
	_, err := wget(t, proxyClient(), key)
	requireCode(t, err, "NoSuchKey")
	requireSourceUnchanged(t, key)
}

func TestDeleteLocalAndMissing(t *testing.T) {
	wput(t, "local/gone.bin", []byte("short-lived"))
	wdelete(t, "local/gone.bin")
	_, err := wget(t, proxyClient(), "local/gone.bin")
	requireCode(t, err, "NoSuchKey")
	wdelete(t, "local/gone.bin")
	wdelete(t, "never/existed")
}

func TestDeleteObjects(t *testing.T) {
	ctx := context.Background()
	wput(t, "batch/local.bin", []byte("x"))
	keys := []string{"batch/local.bin", "c/sub/file-00.bin", "c/sub/file-01.bin", "batch/missing"}
	var objs []types.ObjectIdentifier
	for _, k := range keys {
		objs = append(objs, types.ObjectIdentifier{Key: aws.String(k)})
	}
	out, err := proxyClient().DeleteObjects(ctx, &s3.DeleteObjectsInput{Bucket: aws.String(wbucket), Delete: &types.Delete{Objects: objs}})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Errors) != 0 || len(out.Deleted) != len(keys) {
		t.Fatalf("expected %d deleted, 0 errors: %+v", len(keys), out)
	}
	for _, k := range keys {
		_, err := wget(t, proxyClient(), k)
		requireCode(t, err, "NoSuchKey")
	}
	requireSourceUnchanged(t, "c/sub/file-00.bin")
	requireSourceUnchanged(t, "c/sub/file-01.bin")
}

func TestConditionalPut(t *testing.T) {
	ctx := context.Background()
	c := proxyClient()
	put := func(key string, ifMatch, ifNoneMatch *string) error {
		_, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(wbucket), Key: aws.String(key),
			Body: bytes.NewReader([]byte("conditional")), IfMatch: ifMatch, IfNoneMatch: ifNoneMatch})
		return err
	}
	// object exists in the source -> If-None-Match: * fails
	requireCode(t, put("c/sub/file-02.bin", nil, aws.String("*")), "PreconditionFailed")
	// new object -> allowed, afterwards no longer
	if err := put("conditional/new.bin", nil, aws.String("*")); err != nil {
		t.Fatal(err)
	}
	requireCode(t, put("conditional/new.bin", nil, aws.String("*")), "PreconditionFailed")
	// If-Match with the ETag of the source version -> allowed
	head, err := srcAdmin.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(wbucket), Key: aws.String("c/sub/file-03.bin")})
	if err != nil {
		t.Fatal(err)
	}
	if err := put("c/sub/file-03.bin", head.ETag, nil); err != nil {
		t.Fatalf("If-Match with source ETag: %v", err)
	}
	// now the ETag of the local version applies
	requireCode(t, put("c/sub/file-03.bin", head.ETag, nil), "PreconditionFailed")
	requireSourceUnchanged(t, "c/sub/file-02.bin")
	requireSourceUnchanged(t, "c/sub/file-03.bin")
}

func TestChecksums(t *testing.T) {
	ctx := context.Background()
	c := proxyClient()
	data := randBytes(50_000)
	sum := sha256.Sum256(data)
	want := base64.StdEncoding.EncodeToString(sum[:])

	out, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(wbucket), Key: aws.String("csum/sha256.bin"),
		Body: bytes.NewReader(data), ChecksumAlgorithm: types.ChecksumAlgorithmSha256})
	if err != nil {
		t.Fatal(err)
	}
	if aws.ToString(out.ChecksumSHA256) != want {
		t.Fatalf("PUT response: SHA256 %q, expected %q", aws.ToString(out.ChecksumSHA256), want)
	}
	g, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(wbucket), Key: aws.String("csum/sha256.bin"), ChecksumMode: types.ChecksumModeEnabled})
	if err != nil {
		t.Fatal(err)
	}
	g.Body.Close()
	if aws.ToString(g.ChecksumSHA256) != want {
		t.Fatalf("GET: SHA256 %q, expected %q", aws.ToString(g.ChecksumSHA256), want)
	}

	// A wrong checksum is rejected, the object is not created.
	_, err = c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(wbucket), Key: aws.String("csum/wrong.bin"),
		Body: bytes.NewReader(data), ChecksumCRC32: aws.String("AAAAAA==")})
	if err == nil {
		t.Fatal("wrong checksum was accepted")
	}
	_, err = wget(t, c, "csum/wrong.bin")
	requireCode(t, err, "NoSuchKey")
}

// Over http minio-go uses signed chunks (STREAMING-AWS4-HMAC-SHA256-PAYLOAD).
func TestSignedChunkedUpload(t *testing.T) {
	ctx := context.Background()
	mc, err := minio.New(proxyEndpoint[len("http://"):], &minio.Options{Creds: miniocreds.NewStaticV4(proxyAK, proxySK, ""), Region: "us-east-1"})
	if err != nil {
		t.Fatal(err)
	}
	for name, opts := range map[string]minio.PutObjectOptions{
		"signed-chunked":        {},
		"signed-chunked-crc32c": {AutoChecksum: minio.ChecksumCRC32C},
		"signed-chunked-sha256": {AutoChecksum: minio.ChecksumSHA256},
	} {
		t.Run(name, func(t *testing.T) {
			data := randBytes(3 << 20)
			key := "chunked/" + name
			if _, err := mc.PutObject(ctx, wbucket, key, bytes.NewReader(data), int64(len(data)), opts); err != nil {
				t.Fatal(err)
			}
			got, err := wget(t, proxyClient(), key)
			if err != nil || !bytes.Equal(got, data) {
				t.Fatalf("content differs (%d vs %d bytes): %v", len(got), len(data), err)
			}
		})
	}
	// A wrong secret is rejected with minio-go as well.
	bad, _ := minio.New(proxyEndpoint[len("http://"):], &minio.Options{Creds: miniocreds.NewStaticV4(proxyAK, "wrong", ""), Region: "us-east-1"})
	if _, err := bad.PutObject(ctx, wbucket, "chunked/rejected", bytes.NewReader([]byte("x")), 1, minio.PutObjectOptions{}); err == nil {
		t.Fatal("wrong secret was accepted")
	}
}
