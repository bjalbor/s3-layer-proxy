//go:build integration

package integration

import (
	"bytes"
	"context"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// Listing merge against a reference: the same operations are applied through
// the proxy to "merge" and directly in SeaweedFS to "expected-merge".
// Afterwards the proxy listing must match the reference listing.

type op struct {
	del  bool
	key  string
	data []byte
}

func applyOps(t *testing.T, c *s3.Client, bucket string, ops []op) {
	t.Helper()
	ctx := context.Background()
	for _, o := range ops {
		var err error
		if o.del {
			_, err = c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(o.key)})
		} else {
			_, err = c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(o.key), Body: bytes.NewReader(o.data)})
		}
		if err != nil {
			t.Fatalf("%s %+v: %v", bucket, o.key, err)
		}
	}
}

// fullListV2 collects all pages as "key size etag" or "prefix/".
func fullListV2(t *testing.T, c *s3.Client, bucket, prefix, delim string, maxKeys int32) []string {
	t.Helper()
	var out []string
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
		if maxKeys > 0 && len(page.Contents)+len(page.CommonPrefixes) > int(maxKeys) {
			t.Fatalf("page exceeds MaxKeys %d", maxKeys)
		}
		out = append(out, describe(page.Contents, page.CommonPrefixes)...)
	}
	return out
}

func fullListV1(t *testing.T, c *s3.Client, bucket, prefix, delim string, maxKeys int32) []string {
	t.Helper()
	var out []string
	marker := ""
	for i := 0; i < 10000; i++ {
		in := &s3.ListObjectsInput{Bucket: aws.String(bucket), Prefix: aws.String(prefix), Delimiter: aws.String(delim), Marker: aws.String(marker)}
		if maxKeys > 0 {
			in.MaxKeys = aws.Int32(maxKeys)
		}
		page, err := c.ListObjects(context.Background(), in)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, describe(page.Contents, page.CommonPrefixes)...)
		if !aws.ToBool(page.IsTruncated) {
			return out
		}
		marker = aws.ToString(page.NextMarker)
		if marker == "" && len(page.Contents) > 0 {
			marker = aws.ToString(page.Contents[len(page.Contents)-1].Key)
		}
	}
	t.Fatal("pagination does not end")
	return nil
}

// describe brings the objects and CommonPrefixes of a page into the common
// S3 order (by key or prefix).
func describe(objs []types.Object, prefixes []types.CommonPrefix) []string {
	type entry struct{ name, text string }
	var es []entry
	for _, o := range objs {
		es = append(es, entry{aws.ToString(o.Key), fmt.Sprintf("%s %d %s", aws.ToString(o.Key), aws.ToInt64(o.Size), aws.ToString(o.ETag))})
	}
	for _, p := range prefixes {
		es = append(es, entry{aws.ToString(p.Prefix), aws.ToString(p.Prefix)})
	}
	sort.Slice(es, func(i, j int) bool { return es[i].name < es[j].name })
	out := make([]string, len(es))
	for i, e := range es {
		out[i] = e.text
	}
	return out
}

// referenceList lists the expected bucket and aligns it with AWS semantics:
// SeaweedFS removes empty "folders" only after a delay and keeps returning
// them as CommonPrefix although no object is left below. AWS (and the
// proxy) do not return such prefixes.
func referenceList(t *testing.T, prefix, delim string) []string {
	t.Helper()
	var out []string
	for _, e := range fullListV2(t, srcAdmin, oracleBucket, prefix, delim, 0) {
		if strings.Contains(e, " ") { // object
			out = append(out, e)
			continue
		}
		res, err := srcAdmin.ListObjectsV2(context.Background(), &s3.ListObjectsV2Input{
			Bucket: aws.String(oracleBucket), Prefix: aws.String(e), MaxKeys: aws.Int32(1)})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Contents) > 0 {
			out = append(out, e)
		}
	}
	return out
}

func TestListMergeAgainstReference(t *testing.T) {
	ops := []op{
		{key: "a/file-01.bin", data: []byte("overwrites source")},
		{key: "a/file-99.bin", data: []byte("new in existing group")},
		{key: "new/x/1.bin", data: []byte("new group")},
		{key: "new/x/2.bin", data: []byte("new group")},
		{key: "aa.bin", data: []byte("between a/ and b/")},
		{key: "a.bin", data: []byte("before a/")},
		{key: "special/ß €.txt", data: []byte("special characters")},
		{del: true, key: "b/file-00.bin"},
		{del: true, key: "z-last.bin"},
		{del: true, key: "does-not-exist"},
		{del: true, key: "a/file-02.bin"},
		{key: "a/file-02.bin", data: []byte("back again")},
	}
	// delete group c/sub/ completely -> must also disappear as CommonPrefix
	for i := 0; i < 5; i++ {
		ops = append(ops, op{del: true, key: fmt.Sprintf("c/sub/file-%02d.bin", i)})
	}
	applyOps(t, proxyClient(), mbucket, ops)
	applyOps(t, srcAdmin, oracleBucket, ops)

	cases := []struct {
		prefix, delim string
		maxKeys       int32
	}{
		{"", "", 0}, {"", "/", 0}, {"c/", "/", 0}, {"c/", "", 0}, {"a/", "", 0},
		{"", "", 3}, {"", "/", 1}, {"", "/", 2}, {"a", "/", 2}, {"new/", "/", 1}, {"special/", "", 1},
		{"", "file", 0}, {"missing/", "/", 0},
	}
	for _, tc := range cases {
		name := fmt.Sprintf("p=%q d=%q mk=%d", tc.prefix, tc.delim, tc.maxKeys)
		want := referenceList(t, tc.prefix, tc.delim)
		if got := fullListV2(t, proxyClient(), mbucket, tc.prefix, tc.delim, tc.maxKeys); !reflect.DeepEqual(got, want) {
			t.Errorf("V2 %s:\nproxy:     %v\nreference: %v", name, got, want)
		}
		if got := fullListV1(t, proxyClient(), mbucket, tc.prefix, tc.delim, tc.maxKeys); !reflect.DeepEqual(got, want) {
			t.Errorf("V1 %s:\nproxy:     %v\nreference: %v", name, got, want)
		}
	}

	// The source ("merge") is unchanged – checked in TestMain.
}

func TestListInvalidContinuationToken(t *testing.T) {
	_, err := proxyClient().ListObjectsV2(context.Background(), &s3.ListObjectsV2Input{
		Bucket: aws.String(mbucket), ContinuationToken: aws.String("invalid")})
	requireCode(t, err, "InvalidToken")
}
