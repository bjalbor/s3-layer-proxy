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
	data := []byte("prüfsumme per Content-MD5")
	sum := md5.Sum(data)
	_, err := proxyClient().PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(wbucket), Key: aws.String("md5/ok"),
		Body: bytes.NewReader(data), ContentMD5: aws.String(base64.StdEncoding.EncodeToString(sum[:]))})
	if err != nil {
		t.Fatalf("korrekte Content-MD5: %v", err)
	}
	wrong := md5.Sum([]byte("anderer inhalt"))
	_, err = proxyClient().PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(wbucket), Key: aws.String("md5/falsch"),
		Body: bytes.NewReader(data), ContentMD5: aws.String(base64.StdEncoding.EncodeToString(wrong[:]))})
	requireCode(t, err, "BadDigest")
	_, err = wget(t, proxyClient(), "md5/falsch")
	requireCode(t, err, "NoSuchKey")
}

// Der Layer (Objekte, Tombstones, laufende Multipart-Uploads) übersteht einen
// Neustart des Proxys.
func TestPersistenceAcrossRestart(t *testing.T) {
	ctx := context.Background()
	c := proxyClient()
	neu := randBytes(4096)
	wput(t, "restart/neu.bin", neu)
	ueber := []byte("überschreibt die Quelle, auch nach Neustart")
	wput(t, "c/sub/datei-04.bin", ueber)
	wdelete(t, "b/datei-01.bin")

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
		t.Fatalf("Neustart: %v", err)
	}
	c = proxyClient()

	requireContent(t, "restart/neu.bin", neu)
	requireContent(t, "c/sub/datei-04.bin", ueber)
	_, err = wget(t, c, "b/datei-01.bin")
	requireCode(t, err, "NoSuchKey")
	requireSourceUnchanged(t, "c/sub/datei-04.bin")
	requireSourceUnchanged(t, "b/datei-01.bin")

	if _, err := c.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: aws.String(wbucket), Key: aws.String("restart/mp.bin"),
		UploadId: cmu.UploadId, MultipartUpload: &types.CompletedMultipartUpload{Parts: []types.CompletedPart{
			{PartNumber: aws.Int32(1), ETag: up.ETag}}}}); err != nil {
		t.Fatalf("Complete nach Neustart: %v", err)
	}
	requireContent(t, "restart/mp.bin", part)
}
