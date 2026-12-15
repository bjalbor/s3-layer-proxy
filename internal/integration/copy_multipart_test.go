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

// Copy and multipart tests run against the bucket "overlay".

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
		t.Fatalf("%s: content differs (%d vs %d bytes)", key, len(got), len(want))
	}
}

func TestCopyFromSource(t *testing.T) {
	ctx := context.Background()
	if err := wcopy(t, "a/file-03.bin", "copy/a3.bin", nil); err != nil {
		t.Fatal(err)
	}
	requireContent(t, "copy/a3.bin", wseeded["a/file-03.bin"])
	// destination exists only in the layer
	_, err := srcAdmin.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(wbucket), Key: aws.String("copy/a3.bin")})
	requireStatus(t, err, http.StatusNotFound)

	// COPY keeps the source metadata, REPLACE sets new metadata
	if err := wcopy(t, "root.txt", "copy/root-copy.txt", nil); err != nil {
		t.Fatal(err)
	}
	head, err := proxyClient().HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(wbucket), Key: aws.String("copy/root-copy.txt")})
	if err != nil || aws.ToString(head.ContentType) != "text/plain" || head.Metadata["origin"] != "source" {
		t.Fatalf("COPY: metadata not copied: %+v %v", head, err)
	}
	err = wcopy(t, "root.txt", "copy/root-replace.txt", func(in *s3.CopyObjectInput) {
		in.MetadataDirective = types.MetadataDirectiveReplace
		in.ContentType = aws.String("application/x-new")
		in.Metadata = map[string]string{"new": "yes"}
	})
	if err != nil {
		t.Fatal(err)
	}
	head, err = proxyClient().HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(wbucket), Key: aws.String("copy/root-replace.txt")})
	if err != nil || aws.ToString(head.ContentType) != "application/x-new" || head.Metadata["new"] != "yes" || head.Metadata["origin"] != "" {
		t.Fatalf("REPLACE: wrong metadata: %+v %v", head, err)
	}
}

func TestCopyFromLayerOntoSourceKey(t *testing.T) {
	data := []byte("local version")
	wput(t, "copy/local.bin", data)
	if err := wcopy(t, "copy/local.bin", "a/file-04.bin", nil); err != nil {
		t.Fatal(err)
	}
	requireContent(t, "a/file-04.bin", data)
	requireSourceUnchanged(t, "a/file-04.bin")
}

func TestCopyToSelf(t *testing.T) {
	requireCode(t, wcopy(t, "root.txt", "root.txt", nil), "InvalidRequest")
	err := wcopy(t, "root.txt", "root.txt", func(in *s3.CopyObjectInput) {
		in.MetadataDirective = types.MetadataDirectiveReplace
		in.Metadata = map[string]string{"changed": "yes"}
	})
	if err != nil {
		t.Fatal(err)
	}
	head, _ := proxyClient().HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(wbucket), Key: aws.String("root.txt")})
	if head == nil || head.Metadata["changed"] != "yes" {
		t.Fatalf("metadata not replaced: %+v", head)
	}
	requireContent(t, "root.txt", wseeded["root.txt"])
	requireSourceUnchanged(t, "root.txt")
}

func TestCopyErrors(t *testing.T) {
	requireCode(t, wcopy(t, "does/not/exist", "copy/x", nil), "NoSuchKey")
	wdelete(t, "b/file-04.bin")
	requireCode(t, wcopy(t, "b/file-04.bin", "copy/y", nil), "NoSuchKey")

	head, err := srcAdmin.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(wbucket), Key: aws.String("z-last.bin")})
	if err != nil {
		t.Fatal(err)
	}
	requireCode(t, wcopy(t, "z-last.bin", "copy/z", func(in *s3.CopyObjectInput) { in.CopySourceIfMatch = aws.String(`"wrong"`) }), "PreconditionFailed")
	requireCode(t, wcopy(t, "z-last.bin", "copy/z", func(in *s3.CopyObjectInput) { in.CopySourceIfNoneMatch = head.ETag }), "PreconditionFailed")
	if err := wcopy(t, "z-last.bin", "copy/z", func(in *s3.CopyObjectInput) { in.CopySourceIfMatch = head.ETag }); err != nil {
		t.Fatalf("matching If-Match: %v", err)
	}
	_, err = proxyClient().CopyObject(context.Background(), &s3.CopyObjectInput{Bucket: aws.String(wbucket), Key: aws.String("copy/q"), CopySource: aws.String("no-such-bucket/x")})
	requireCode(t, err, "NoSuchBucket")
}

func TestMultipartUpload(t *testing.T) {
	ctx := context.Background()
	data := randBytes(17 << 20) // 5+5+5+2 MiB
	up := manager.NewUploader(proxyClient(), func(u *manager.Uploader) { u.PartSize = 5 << 20 })
	out, err := up.Upload(ctx, &s3.PutObjectInput{Bucket: aws.String(wbucket), Key: aws.String("mp/17mib.bin"),
		Body: bytes.NewReader(data), ContentType: aws.String("application/x-mp"), Metadata: map[string]string{"mp": "yes"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(aws.ToString(out.ETag), `-4"`) {
		t.Errorf("multipart ETag %q does not end in -4", aws.ToString(out.ETag))
	}
	requireContent(t, "mp/17mib.bin", data)

	head, err := proxyClient().HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(wbucket), Key: aws.String("mp/17mib.bin"), PartNumber: aws.Int32(2)})
	if err != nil || aws.ToInt64(head.ContentLength) != 5<<20 || aws.ToInt32(head.PartsCount) != 4 ||
		aws.ToString(head.ContentType) != "application/x-mp" || head.Metadata["mp"] != "yes" {
		t.Fatalf("HEAD partNumber=2: %+v %v", head, err)
	}
	g, err := proxyClient().GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(wbucket), Key: aws.String("mp/17mib.bin"), PartNumber: aws.Int32(4)})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(g.Body)
	g.Body.Close()
	if !bytes.Equal(got, data[15<<20:]) {
		t.Fatalf("GET partNumber=4: %d bytes", len(got))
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
			_, _ = io.Copy(io.Discard, g.Body) // the SDK verifies FULL_OBJECT checksums while reading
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

	id1 := create("ll/one")
	id2 := create("ll/two")
	lu, err := c.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{Bucket: aws.String(wbucket), Prefix: aws.String("ll/")})
	if err != nil || len(lu.Uploads) != 2 {
		t.Fatalf("ListMultipartUploads: %+v %v", lu, err)
	}

	small := randBytes(1000)
	e1 := part("ll/one", id1, 1, small)
	e2 := part("ll/one", id1, 2, small)
	lp, err := c.ListParts(ctx, &s3.ListPartsInput{Bucket: aws.String(wbucket), Key: aws.String("ll/one"), UploadId: aws.String(id1)})
	if err != nil || len(lp.Parts) != 2 || aws.ToInt64(lp.Parts[0].Size) != 1000 {
		t.Fatalf("ListParts: %+v %v", lp, err)
	}

	requireCode(t, complete("ll/one", id1, cp(1, e1), cp(2, e2)), "EntityTooSmall")
	requireCode(t, complete("ll/one", id1, cp(2, e2), cp(1, e1)), "InvalidPartOrder")
	requireCode(t, complete("ll/one", id1, cp(1, `"wrong"`)), "InvalidPart")
	requireCode(t, complete("ll/one", id1, cp(3, e1)), "InvalidPart")
	// a single (last) part may be small
	if err := complete("ll/one", id1, cp(1, e1)); err != nil {
		t.Fatal(err)
	}
	requireContent(t, "ll/one", small)
	requireCode(t, complete("ll/one", id1, cp(1, e1)), "NoSuchUpload")

	if _, err := c.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{Bucket: aws.String(wbucket), Key: aws.String("ll/two"), UploadId: aws.String(id2)}); err != nil {
		t.Fatal(err)
	}
	_, err = c.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{Bucket: aws.String(wbucket), Key: aws.String("ll/two"), UploadId: aws.String(id2)})
	requireCode(t, err, "NoSuchUpload")
	_, err = wget(t, c, "ll/two")
	requireCode(t, err, "NoSuchKey")
	lu, _ = c.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{Bucket: aws.String(wbucket), Prefix: aws.String("ll/")})
	if len(lu.Uploads) != 0 {
		t.Fatalf("uploads after complete/abort: %+v", lu.Uploads)
	}
}

// UploadPartCopy: copy a large source object in two parts (like aws s3 cp s3:// s3:// from 8 MiB).
func TestUploadPartCopy(t *testing.T) {
	ctx := context.Background()
	c := proxyClient()
	key := "a/file-00.bin" // existing source key gets overlaid
	src := wseeded["large/12mib.bin"]
	cmu, err := c.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String(wbucket), Key: aws.String(key)})
	if err != nil {
		t.Fatal(err)
	}
	split := int64(7 << 20)
	var parts []types.CompletedPart
	for i, rng := range []string{fmt.Sprintf("bytes=0-%d", split-1), fmt.Sprintf("bytes=%d-%d", split, len(src)-1)} {
		out, err := c.UploadPartCopy(ctx, &s3.UploadPartCopyInput{Bucket: aws.String(wbucket), Key: aws.String(key),
			UploadId: cmu.UploadId, PartNumber: aws.Int32(int32(i + 1)),
			CopySource: aws.String(wbucket + "/large/12mib.bin"), CopySourceRange: aws.String(rng)})
		if err != nil {
			t.Fatalf("UploadPartCopy %s: %v", rng, err)
		}
		parts = append(parts, types.CompletedPart{PartNumber: aws.Int32(int32(i + 1)), ETag: out.CopyPartResult.ETag})
	}
	_, err = c.UploadPartCopy(ctx, &s3.UploadPartCopyInput{Bucket: aws.String(wbucket), Key: aws.String(key),
		UploadId: cmu.UploadId, PartNumber: aws.Int32(3),
		CopySource: aws.String(wbucket + "/large/12mib.bin"), CopySourceRange: aws.String(fmt.Sprintf("bytes=0-%d", len(src)))})
	requireCode(t, err, "InvalidRange")

	if _, err := c.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: aws.String(wbucket), Key: aws.String(key),
		UploadId: cmu.UploadId, MultipartUpload: &types.CompletedMultipartUpload{Parts: parts}}); err != nil {
		t.Fatal(err)
	}
	requireContent(t, key, src)
	requireSourceUnchanged(t, key)
	requireSourceUnchanged(t, "large/12mib.bin")
}

// The aws cli calls GetObjectTagging before multipart copies.
func TestGetObjectTaggingEmpty(t *testing.T) {
	ctx := context.Background()
	for _, key := range []string{"z-last.bin", "copy/local.bin"} {
		out, err := proxyClient().GetObjectTagging(ctx, &s3.GetObjectTaggingInput{Bucket: aws.String(wbucket), Key: aws.String(key)})
		if err != nil || len(out.TagSet) != 0 {
			t.Fatalf("%s: %+v %v", key, out, err)
		}
	}
	_, err := proxyClient().GetObjectTagging(ctx, &s3.GetObjectTaggingInput{Bucket: aws.String(wbucket), Key: aws.String("missing")})
	requireCode(t, err, "NoSuchKey")
}

// minio-go: stream of unknown length -> multipart with signed chunks
// (the case in which gofakes3 corrupted data during the spike).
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
