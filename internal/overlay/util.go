package overlay

import (
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/versity/versitygw/s3response"
)

// nonEmpty liefert nil für nil oder "". versitygw übergibt nicht gesetzte
// Parameter teils als Zeiger auf "", die Quelle soll sie aber nicht sehen.
func nonEmpty(s *string) *string {
	if s == nil || *s == "" {
		return nil
	}
	return s
}

func convertObjects(in []types.Object) []s3response.Object {
	out := make([]s3response.Object, 0, len(in))
	for _, o := range in {
		out = append(out, s3response.Object{
			Key:               o.Key,
			ETag:              o.ETag,
			Size:              o.Size,
			LastModified:      o.LastModified,
			StorageClass:      o.StorageClass,
			ChecksumAlgorithm: o.ChecksumAlgorithm,
			ChecksumType:      o.ChecksumType,
		})
	}
	return out
}

// lastEntry liefert den lexikografisch größten Eintrag einer Listing-Seite
// (Key oder CommonPrefix) – Grundlage für NextMarker in ListObjects v1.
func lastEntry(objs []s3response.Object, prefixes []types.CommonPrefix) string {
	last := ""
	if n := len(objs); n > 0 {
		last = aws.ToString(objs[n-1].Key)
	}
	if n := len(prefixes); n > 0 {
		if p := aws.ToString(prefixes[n-1].Prefix); p > last {
			last = p
		}
	}
	return last
}
