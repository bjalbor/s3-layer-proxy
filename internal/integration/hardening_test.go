//go:build integration

package integration

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

func TestContentMD5(t *testing.T) {
	ctx := context.Background()
	data := []byte("checksum via Content-MD5")
	sum := md5.Sum(data)
	_, err := proxyClient().PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(wbucket), Key: aws.String("md5/ok"),
		Body: bytes.NewReader(data), ContentMD5: aws.String(base64.StdEncoding.EncodeToString(sum[:]))})
	if err != nil {
		t.Fatalf("correct Content-MD5: %v", err)
	}
	wrong := md5.Sum([]byte("other content"))
	_, err = proxyClient().PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(wbucket), Key: aws.String("md5/wrong"),
		Body: bytes.NewReader(data), ContentMD5: aws.String(base64.StdEncoding.EncodeToString(wrong[:]))})
	requireCode(t, err, "BadDigest")
	_, err = wget(t, proxyClient(), "md5/wrong")
	requireCode(t, err, "NoSuchKey")
}

// The layer (objects, tombstones, pending multipart uploads) survives a
// restart of the proxy.
func TestPersistenceAcrossRestart(t *testing.T) {
	ctx := context.Background()
	c := proxyClient()
	fresh := randBytes(4096)
	wput(t, "restart/new.bin", fresh)
	overwrite := []byte("overwrites the source, also after a restart")
	wput(t, "c/sub/file-04.bin", overwrite)
	wdelete(t, "b/file-01.bin")

	cmu, err := c.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String(wbucket), Key: aws.String("restart/mp.bin")})
	if err != nil {
		t.Fatal(err)
	}
	part := randBytes(1000)
	up, err := c.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String(wbucket), Key: aws.String("restart/mp.bin"),
		UploadId: cmu.UploadId, PartNumber: aws.Int32(1), Body: bytes.NewReader(part)})
	if err != nil {
		t.Fatal(err)
	}

	if err := restartProxy(); err != nil {
		t.Fatalf("restart: %v", err)
	}
	c = proxyClient()

	requireContent(t, "restart/new.bin", fresh)
	requireContent(t, "c/sub/file-04.bin", overwrite)
	_, err = wget(t, c, "b/file-01.bin")
	requireCode(t, err, "NoSuchKey")
	requireSourceUnchanged(t, "c/sub/file-04.bin")
	requireSourceUnchanged(t, "b/file-01.bin")

	if _, err := c.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: aws.String(wbucket), Key: aws.String("restart/mp.bin"),
		UploadId: cmu.UploadId, MultipartUpload: &types.CompletedMultipartUpload{Parts: []types.CompletedPart{
			{PartNumber: aws.Int32(1), ETag: up.ETag}}}}); err != nil {
		t.Fatalf("complete after restart: %v", err)
	}
	requireContent(t, "restart/mp.bin", part)
}
