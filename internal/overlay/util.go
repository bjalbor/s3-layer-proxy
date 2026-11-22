package overlay

import (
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
