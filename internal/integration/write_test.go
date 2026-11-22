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

// Schreibtests laufen gegen den Bucket "ueberlagerung".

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

// requireSourceUnchanged prüft direkt an der Quelle, dass key unverändert ist.
func requireSourceUnchanged(t *testing.T, key string) {
	t.Helper()
	got, err := wget(t, srcAdmin, key)
	if err != nil {
		t.Fatalf("Quelle %s: %v", key, err)
	}
	if !bytes.Equal(got, wseeded[key]) {
		t.Fatalf("Quelle %s wurde verändert", key)
	}
}

// Szenario c: Datei, die nicht in der Quelle existiert, wird lokal geschrieben
// und danach aus dem Layer geliefert.
func TestWriteNewObject(t *testing.T) {
	data := randBytes(100_000)
	out := wput(t, "neu/c.bin", data)
	got, err := wget(t, proxyClient(), "neu/c.bin")
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("Inhalt weicht ab: %v", err)
	}
	head, err := proxyClient().HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(wbucket), Key: aws.String("neu/c.bin")})
	if err != nil || aws.ToString(head.ETag) != aws.ToString(out.ETag) || aws.ToInt64(head.ContentLength) != int64(len(data)) {
		t.Fatalf("HEAD passt nicht: %+v %v", head, err)
	}
	// In der Quelle existiert das Objekt nicht.
	_, err = srcAdmin.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(wbucket), Key: aws.String("neu/c.bin")})
	requireStatus(t, err, http.StatusNotFound)
}

// Szenario d: Datei, die in der Quelle existiert, wird überschrieben; der Proxy
// liefert die neue Version, die Quelle behält die alte.
func TestOverwriteSourceObject(t *testing.T) {
	key := "a/datei-01.bin"
	data := []byte("neue Version aus dem Layer")
	wput(t, key, data)
	got, err := wget(t, proxyClient(), key)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("Proxy liefert nicht die neue Version: %q %v", got, err)
	}
	requireSourceUnchanged(t, key)
}

func TestMetadataAndContentType(t *testing.T) {
	ctx := context.Background()
	_, err := proxyClient().PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(wbucket), Key: aws.String("meta/x.json"), Body: bytes.NewReader([]byte("{}")),
		ContentType: aws.String("application/json"), CacheControl: aws.String("no-cache"),
		ContentDisposition: aws.String(`attachment; filename="x.json"`),
		Metadata:           map[string]string{"projekt": "bwb", "stufe": "2"},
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
		head.Metadata["projekt"] != "bwb" || head.Metadata["stufe"] != "2" {
		t.Fatalf("Metadaten nicht übernommen: %+v", head)
	}
}

func TestLocalRangeAndConditional(t *testing.T) {
	ctx := context.Background()
	c := proxyClient()
	data := randBytes(1 << 20)
	out := wput(t, "lokal/range.bin", data)

	r, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(wbucket), Key: aws.String("lokal/range.bin"), Range: aws.String("bytes=1000-1999")})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(r.Body)
	r.Body.Close()
	if !bytes.Equal(got, data[1000:2000]) || aws.ToString(r.ContentRange) != "bytes 1000-1999/1048576" {
		t.Fatalf("Range falsch: %d Bytes, Content-Range %q", len(got), aws.ToString(r.ContentRange))
	}
	_, err = c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(wbucket), Key: aws.String("lokal/range.bin"), Range: aws.String("bytes=99999999-")})
	requireCode(t, err, "InvalidRange")

	_, err = c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(wbucket), Key: aws.String("lokal/range.bin"), IfNoneMatch: out.ETag})
	requireStatus(t, err, http.StatusNotModified)
	_, err = c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(wbucket), Key: aws.String("lokal/range.bin"), IfMatch: aws.String(`"falsch"`)})
	requireCode(t, err, "PreconditionFailed")
}

// Löschen eines Quellobjekts: Tombstone verdeckt es, die Quelle bleibt unverändert,
// ein erneuter PUT macht es wieder sichtbar.
func TestDeleteSourceObject(t *testing.T) {
	ctx := context.Background()
	key := "b/datei-02.bin"
	wdelete(t, key)

	_, err := wget(t, proxyClient(), key)
	requireCode(t, err, "NoSuchKey")
	_, err = proxyClient().HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(wbucket), Key: aws.String(key)})
	requireStatus(t, err, http.StatusNotFound)
	requireSourceUnchanged(t, key)

	wdelete(t, key) // erneutes Löschen ist erfolgreich

	data := []byte("wieder da")
	wput(t, key, data)
	got, err := wget(t, proxyClient(), key)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("nach erneutem PUT: %q %v", got, err)
	}
	requireSourceUnchanged(t, key)
}

// Löschen eines überschriebenen Quellobjekts darf nicht die Quellversion
// wieder sichtbar machen.
func TestDeleteOverwrittenSourceObject(t *testing.T) {
	key := "b/datei-03.bin"
	wput(t, key, []byte("lokal"))
	wdelete(t, key)
	_, err := wget(t, proxyClient(), key)
	requireCode(t, err, "NoSuchKey")
	requireSourceUnchanged(t, key)
}

func TestDeleteLocalAndMissing(t *testing.T) {
	wput(t, "lokal/weg.bin", []byte("kurzlebig"))
	wdelete(t, "lokal/weg.bin")
	_, err := wget(t, proxyClient(), "lokal/weg.bin")
	requireCode(t, err, "NoSuchKey")
	wdelete(t, "lokal/weg.bin")
	wdelete(t, "gab/es/nie")
}

func TestDeleteObjects(t *testing.T) {
	ctx := context.Background()
	wput(t, "batch/lokal.bin", []byte("x"))
	keys := []string{"batch/lokal.bin", "c/sub/datei-00.bin", "c/sub/datei-01.bin", "batch/gibtsnicht"}
	var objs []types.ObjectIdentifier
	for _, k := range keys {
		objs = append(objs, types.ObjectIdentifier{Key: aws.String(k)})
	}
	out, err := proxyClient().DeleteObjects(ctx, &s3.DeleteObjectsInput{Bucket: aws.String(wbucket), Delete: &types.Delete{Objects: objs}})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Errors) != 0 || len(out.Deleted) != len(keys) {
		t.Fatalf("erwartet %d gelöscht, 0 Fehler: %+v", len(keys), out)
	}
	for _, k := range keys {
		_, err := wget(t, proxyClient(), k)
		requireCode(t, err, "NoSuchKey")
	}
	requireSourceUnchanged(t, "c/sub/datei-00.bin")
	requireSourceUnchanged(t, "c/sub/datei-01.bin")
}

func TestConditionalPut(t *testing.T) {
	ctx := context.Background()
	c := proxyClient()
	put := func(key string, ifMatch, ifNoneMatch *string) error {
		_, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(wbucket), Key: aws.String(key),
			Body: bytes.NewReader([]byte("bedingt")), IfMatch: ifMatch, IfNoneMatch: ifNoneMatch})
		return err
	}
	// Objekt existiert in der Quelle -> If-None-Match: * schlägt fehl
	requireCode(t, put("c/sub/datei-02.bin", nil, aws.String("*")), "PreconditionFailed")
	// Neues Objekt -> erlaubt, danach nicht mehr
	if err := put("bedingt/neu.bin", nil, aws.String("*")); err != nil {
		t.Fatal(err)
	}
	requireCode(t, put("bedingt/neu.bin", nil, aws.String("*")), "PreconditionFailed")
	// If-Match mit ETag der Quellversion -> erlaubt
	head, err := srcAdmin.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(wbucket), Key: aws.String("c/sub/datei-03.bin")})
	if err != nil {
		t.Fatal(err)
	}
	if err := put("c/sub/datei-03.bin", head.ETag, nil); err != nil {
		t.Fatalf("If-Match mit Quell-ETag: %v", err)
	}
	// Jetzt gilt der ETag der lokalen Version
	requireCode(t, put("c/sub/datei-03.bin", head.ETag, nil), "PreconditionFailed")
	requireSourceUnchanged(t, "c/sub/datei-02.bin")
	requireSourceUnchanged(t, "c/sub/datei-03.bin")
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
		t.Fatalf("PUT-Antwort: SHA256 %q, erwartet %q", aws.ToString(out.ChecksumSHA256), want)
	}
	g, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(wbucket), Key: aws.String("csum/sha256.bin"), ChecksumMode: types.ChecksumModeEnabled})
	if err != nil {
		t.Fatal(err)
	}
	g.Body.Close()
	if aws.ToString(g.ChecksumSHA256) != want {
		t.Fatalf("GET: SHA256 %q, erwartet %q", aws.ToString(g.ChecksumSHA256), want)
	}

	// Falsche Checksumme wird abgelehnt, das Objekt entsteht nicht.
	_, err = c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(wbucket), Key: aws.String("csum/falsch.bin"),
		Body: bytes.NewReader(data), ChecksumCRC32: aws.String("AAAAAA==")})
	if err == nil {
		t.Fatal("falsche Checksumme wurde akzeptiert")
	}
	_, err = wget(t, c, "csum/falsch.bin")
	requireCode(t, err, "NoSuchKey")
}

// minio-go nutzt über http signierte Chunks (STREAMING-AWS4-HMAC-SHA256-PAYLOAD).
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
				t.Fatalf("Inhalt weicht ab (%d vs %d Bytes): %v", len(got), len(data), err)
			}
		})
	}
	// Falsches Secret wird auch bei minio-go abgelehnt.
	bad, _ := minio.New(proxyEndpoint[len("http://"):], &minio.Options{Creds: miniocreds.NewStaticV4(proxyAK, "falsch", ""), Region: "us-east-1"})
	if _, err := bad.PutObject(ctx, wbucket, "chunked/abgelehnt", bytes.NewReader([]byte("x")), 1, minio.PutObjectOptions{}); err == nil {
		t.Fatal("falsches Secret wurde akzeptiert")
	}
}
