//go:build integration

package integration

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/minio/minio-go/v7"
	miniocreds "github.com/minio/minio-go/v7/pkg/credentials"
)

// Copy und Multipart laufen gegen den Bucket "ueberlagerung".

func wcopy(t *testing.T, src, dst string, mod func(*s3.CopyObjectInput)) error {
	t.Helper()
	in := &s3.CopyObjectInput{Bucket: aws.String(wbucket), Key: aws.String(dst), CopySource: aws.String(wbucket + "/" + src)}
	if mod != nil {
		mod(in)
	}
	_, err := proxyClient().CopyObject(context.Background(), in)
	return err
}

func requireContent(t *testing.T, key string, want []byte) {
	t.Helper()
	got, err := wget(t, proxyClient(), key)
	if err != nil {
		t.Fatalf("%s: %v", key, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s: Inhalt weicht ab (%d vs %d Bytes)", key, len(got), len(want))
	}
}

func TestCopyFromSource(t *testing.T) {
	ctx := context.Background()
	if err := wcopy(t, "a/datei-03.bin", "kopie/a3.bin", nil); err != nil {
		t.Fatal(err)
	}
	requireContent(t, "kopie/a3.bin", wseeded["a/datei-03.bin"])
	// Ziel existiert nur im Layer
	_, err := srcAdmin.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(wbucket), Key: aws.String("kopie/a3.bin")})
	requireStatus(t, err, http.StatusNotFound)

	// COPY übernimmt Metadaten der Quelle, REPLACE setzt neue
	if err := wcopy(t, "root.txt", "kopie/root-copy.txt", nil); err != nil {
		t.Fatal(err)
	}
	head, err := proxyClient().HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(wbucket), Key: aws.String("kopie/root-copy.txt")})
	if err != nil || aws.ToString(head.ContentType) != "text/plain" || head.Metadata["herkunft"] != "quelle" {
		t.Fatalf("COPY: Metadaten nicht übernommen: %+v %v", head, err)
	}
	err = wcopy(t, "root.txt", "kopie/root-replace.txt", func(in *s3.CopyObjectInput) {
		in.MetadataDirective = types.MetadataDirectiveReplace
		in.ContentType = aws.String("application/x-neu")
		in.Metadata = map[string]string{"neu": "ja"}
	})
	if err != nil {
		t.Fatal(err)
	}
	head, err = proxyClient().HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(wbucket), Key: aws.String("kopie/root-replace.txt")})
	if err != nil || aws.ToString(head.ContentType) != "application/x-neu" || head.Metadata["neu"] != "ja" || head.Metadata["herkunft"] != "" {
		t.Fatalf("REPLACE: Metadaten falsch: %+v %v", head, err)
	}
}

func TestCopyFromLayerOntoSourceKey(t *testing.T) {
	data := []byte("lokale Version")
	wput(t, "kopie/lokal.bin", data)
	if err := wcopy(t, "kopie/lokal.bin", "a/datei-04.bin", nil); err != nil {
		t.Fatal(err)
	}
	requireContent(t, "a/datei-04.bin", data)
	requireSourceUnchanged(t, "a/datei-04.bin")
}

func TestCopyToSelf(t *testing.T) {
	requireCode(t, wcopy(t, "root.txt", "root.txt", nil), "InvalidRequest")
	err := wcopy(t, "root.txt", "root.txt", func(in *s3.CopyObjectInput) {
		in.MetadataDirective = types.MetadataDirectiveReplace
		in.Metadata = map[string]string{"geaendert": "ja"}
	})
	if err != nil {
		t.Fatal(err)
	}
	head, _ := proxyClient().HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(wbucket), Key: aws.String("root.txt")})
	if head == nil || head.Metadata["geaendert"] != "ja" {
		t.Fatalf("Metadaten nicht ersetzt: %+v", head)
	}
	requireContent(t, "root.txt", wseeded["root.txt"])
	requireSourceUnchanged(t, "root.txt")
}

func TestCopyErrors(t *testing.T) {
	requireCode(t, wcopy(t, "gibt/es/nicht", "kopie/x", nil), "NoSuchKey")
	wdelete(t, "b/datei-04.bin")
	requireCode(t, wcopy(t, "b/datei-04.bin", "kopie/y", nil), "NoSuchKey")

	head, err := srcAdmin.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(wbucket), Key: aws.String("z-last.bin")})
	if err != nil {
		t.Fatal(err)
	}
	requireCode(t, wcopy(t, "z-last.bin", "kopie/z", func(in *s3.CopyObjectInput) { in.CopySourceIfMatch = aws.String(`"falsch"`) }), "PreconditionFailed")
	requireCode(t, wcopy(t, "z-last.bin", "kopie/z", func(in *s3.CopyObjectInput) { in.CopySourceIfNoneMatch = head.ETag }), "PreconditionFailed")
	if err := wcopy(t, "z-last.bin", "kopie/z", func(in *s3.CopyObjectInput) { in.CopySourceIfMatch = head.ETag }); err != nil {
		t.Fatalf("passendes If-Match: %v", err)
	}
	_, err = proxyClient().CopyObject(context.Background(), &s3.CopyObjectInput{Bucket: aws.String(wbucket), Key: aws.String("kopie/q"), CopySource: aws.String("kein-bucket/x")})
	requireCode(t, err, "NoSuchBucket")
}

func TestMultipartUpload(t *testing.T) {
	ctx := context.Background()
	data := randBytes(17 << 20) // 5+5+5+2 MiB
	up := manager.NewUploader(proxyClient(), func(u *manager.Uploader) { u.PartSize = 5 << 20 })
	out, err := up.Upload(ctx, &s3.PutObjectInput{Bucket: aws.String(wbucket), Key: aws.String("mp/17mib.bin"),
		Body: bytes.NewReader(data), ContentType: aws.String("application/x-mp"), Metadata: map[string]string{"mp": "ja"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(aws.ToString(out.ETag), `-4"`) {
		t.Errorf("Multipart-ETag %q endet nicht auf -4", aws.ToString(out.ETag))
	}
	requireContent(t, "mp/17mib.bin", data)

	head, err := proxyClient().HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(wbucket), Key: aws.String("mp/17mib.bin"), PartNumber: aws.Int32(2)})
	if err != nil || aws.ToInt64(head.ContentLength) != 5<<20 || aws.ToInt32(head.PartsCount) != 4 ||
		aws.ToString(head.ContentType) != "application/x-mp" || head.Metadata["mp"] != "ja" {
		t.Fatalf("HEAD partNumber=2: %+v %v", head, err)
	}
	g, err := proxyClient().GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(wbucket), Key: aws.String("mp/17mib.bin"), PartNumber: aws.Int32(4)})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(g.Body)
	g.Body.Close()
	if !bytes.Equal(got, data[15<<20:]) {
		t.Fatalf("GET partNumber=4: %d Bytes", len(got))
	}
	_, err = proxyClient().GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(wbucket), Key: aws.String("mp/17mib.bin"), PartNumber: aws.Int32(5)})
	requireCode(t, err, "InvalidPartNumber")
}

func TestMultipartChecksums(t *testing.T) {
	ctx := context.Background()
	for _, algo := range []types.ChecksumAlgorithm{types.ChecksumAlgorithmCrc32, types.ChecksumAlgorithmCrc32c,
		types.ChecksumAlgorithmSha256, types.ChecksumAlgorithmCrc64nvme} {
		t.Run(string(algo), func(t *testing.T) {
			data := randBytes(11 << 20)
			key := "mp/csum-" + string(algo)
			up := manager.NewUploader(proxyClient(), func(u *manager.Uploader) { u.PartSize = 5 << 20 })
			if _, err := up.Upload(ctx, &s3.PutObjectInput{Bucket: aws.String(wbucket), Key: aws.String(key),
				Body: bytes.NewReader(data), ChecksumAlgorithm: algo}); err != nil {
				t.Fatal(err)
			}
			requireContent(t, key, data)
			g, err := proxyClient().GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(wbucket), Key: aws.String(key), ChecksumMode: types.ChecksumModeEnabled})
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, g.Body) // SDK prüft FULL_OBJECT-Checksummen beim Lesen
			if err := g.Body.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestMultipartLowLevel(t *testing.T) {
	ctx := context.Background()
	c := proxyClient()
	create := func(key string) string {
		out, err := c.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String(wbucket), Key: aws.String(key)})
		if err != nil {
			t.Fatal(err)
		}
		return aws.ToString(out.UploadId)
	}
	part := func(key, id string, nr int32, data []byte) string {
		out, err := c.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String(wbucket), Key: aws.String(key),
			UploadId: aws.String(id), PartNumber: aws.Int32(nr), Body: bytes.NewReader(data)})
		if err != nil {
			t.Fatal(err)
		}
		return aws.ToString(out.ETag)
	}
	complete := func(key, id string, parts ...types.CompletedPart) error {
		_, err := c.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: aws.String(wbucket), Key: aws.String(key),
			UploadId: aws.String(id), MultipartUpload: &types.CompletedMultipartUpload{Parts: parts}})
		return err
	}
	cp := func(nr int32, etag string) types.CompletedPart {
		return types.CompletedPart{PartNumber: aws.Int32(nr), ETag: aws.String(etag)}
	}

	id1 := create("ll/eins")
	id2 := create("ll/zwei")
	lu, err := c.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{Bucket: aws.String(wbucket), Prefix: aws.String("ll/")})
	if err != nil || len(lu.Uploads) != 2 {
		t.Fatalf("ListMultipartUploads: %+v %v", lu, err)
	}

	small := randBytes(1000)
	e1 := part("ll/eins", id1, 1, small)
	e2 := part("ll/eins", id1, 2, small)
	lp, err := c.ListParts(ctx, &s3.ListPartsInput{Bucket: aws.String(wbucket), Key: aws.String("ll/eins"), UploadId: aws.String(id1)})
	if err != nil || len(lp.Parts) != 2 || aws.ToInt64(lp.Parts[0].Size) != 1000 {
		t.Fatalf("ListParts: %+v %v", lp, err)
	}

	requireCode(t, complete("ll/eins", id1, cp(1, e1), cp(2, e2)), "EntityTooSmall")
	requireCode(t, complete("ll/eins", id1, cp(2, e2), cp(1, e1)), "InvalidPartOrder")
	requireCode(t, complete("ll/eins", id1, cp(1, `"falsch"`)), "InvalidPart")
	requireCode(t, complete("ll/eins", id1, cp(3, e1)), "InvalidPart")
	// Einzelner (letzter) Part darf klein sein
	if err := complete("ll/eins", id1, cp(1, e1)); err != nil {
		t.Fatal(err)
	}
	requireContent(t, "ll/eins", small)
	requireCode(t, complete("ll/eins", id1, cp(1, e1)), "NoSuchUpload")

	if _, err := c.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{Bucket: aws.String(wbucket), Key: aws.String("ll/zwei"), UploadId: aws.String(id2)}); err != nil {
		t.Fatal(err)
	}
	_, err = c.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{Bucket: aws.String(wbucket), Key: aws.String("ll/zwei"), UploadId: aws.String(id2)})
	requireCode(t, err, "NoSuchUpload")
	_, err = wget(t, c, "ll/zwei")
	requireCode(t, err, "NoSuchKey")
	lu, _ = c.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{Bucket: aws.String(wbucket), Prefix: aws.String("ll/")})
	if len(lu.Uploads) != 0 {
		t.Fatalf("Uploads nach Complete/Abort: %+v", lu.Uploads)
	}
}

// UploadPartCopy: großes Quellobjekt in zwei Teilen kopieren (wie aws s3 cp s3:// s3:// ab 8 MiB).
func TestUploadPartCopy(t *testing.T) {
	ctx := context.Background()
	c := proxyClient()
	key := "a/datei-00.bin" // vorhandener Quell-Key wird überdeckt
	src := wseeded["gross/12mib.bin"]
	cmu, err := c.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String(wbucket), Key: aws.String(key)})
	if err != nil {
		t.Fatal(err)
	}
	split := int64(7 << 20)
	var parts []types.CompletedPart
	for i, rng := range []string{fmt.Sprintf("bytes=0-%d", split-1), fmt.Sprintf("bytes=%d-%d", split, len(src)-1)} {
		out, err := c.UploadPartCopy(ctx, &s3.UploadPartCopyInput{Bucket: aws.String(wbucket), Key: aws.String(key),
			UploadId: cmu.UploadId, PartNumber: aws.Int32(int32(i + 1)),
			CopySource: aws.String(wbucket + "/gross/12mib.bin"), CopySourceRange: aws.String(rng)})
		if err != nil {
			t.Fatalf("UploadPartCopy %s: %v", rng, err)
		}
		parts = append(parts, types.CompletedPart{PartNumber: aws.Int32(int32(i + 1)), ETag: out.CopyPartResult.ETag})
	}
	_, err = c.UploadPartCopy(ctx, &s3.UploadPartCopyInput{Bucket: aws.String(wbucket), Key: aws.String(key),
		UploadId: cmu.UploadId, PartNumber: aws.Int32(3),
		CopySource: aws.String(wbucket + "/gross/12mib.bin"), CopySourceRange: aws.String(fmt.Sprintf("bytes=0-%d", len(src)))})
	requireCode(t, err, "InvalidRange")

	if _, err := c.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: aws.String(wbucket), Key: aws.String(key),
		UploadId: cmu.UploadId, MultipartUpload: &types.CompletedMultipartUpload{Parts: parts}}); err != nil {
		t.Fatal(err)
	}
	requireContent(t, key, src)
	requireSourceUnchanged(t, key)
	requireSourceUnchanged(t, "gross/12mib.bin")
}

// GetObjectTagging wird von der aws cli vor Multipart-Kopien aufgerufen.
func TestGetObjectTaggingEmpty(t *testing.T) {
	ctx := context.Background()
	for _, key := range []string{"z-last.bin", "kopie/lokal.bin"} {
		out, err := proxyClient().GetObjectTagging(ctx, &s3.GetObjectTaggingInput{Bucket: aws.String(wbucket), Key: aws.String(key)})
		if err != nil || len(out.TagSet) != 0 {
			t.Fatalf("%s: %+v %v", key, out, err)
		}
	}
	_, err := proxyClient().GetObjectTagging(ctx, &s3.GetObjectTaggingInput{Bucket: aws.String(wbucket), Key: aws.String("gibtsnicht")})
	requireCode(t, err, "NoSuchKey")
}

// minio-go: Stream unbekannter Länge -> Multipart mit signierten Chunks
// (der Fall, in dem gofakes3 im Spike Daten beschädigt hat).
func TestMinioStreamingMultipart(t *testing.T) {
	ctx := context.Background()
	mc, err := minio.New(proxyEndpoint[len("http://"):], &minio.Options{Creds: miniocreds.NewStaticV4(proxyAK, proxySK, ""), Region: "us-east-1"})
	if err != nil {
		t.Fatal(err)
	}
	data := randBytes(12 << 20)
	if _, err := mc.PutObject(ctx, wbucket, "mp/minio-stream.bin", io.MultiReader(bytes.NewReader(data)), -1,
		minio.PutObjectOptions{PartSize: 5 << 20}); err != nil {
		t.Fatal(err)
	}
	requireContent(t, "mp/minio-stream.bin", data)
}
