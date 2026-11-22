package overlay

import (
	"context"
	"errors"
	"regexp"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/versity/versitygw/backend"
	"github.com/versity/versitygw/s3api/utils"
	"github.com/versity/versitygw/s3err"
	"github.com/versity/versitygw/s3response"

	"s3-layer-proxy/internal/layer"
)

// openCopySource öffnet die Kopierquelle wie einen Lesezugriff (Layer → Quelle).
// Eine nicht erfüllte Bedingung liefert immer PreconditionFailed (auch bei
// If-None-Match/If-Modified-Since, anders als bei GET).
func (b *Backend) openCopySource(ctx context.Context, copySource string, in *s3.GetObjectInput) (string, string, *s3.GetObjectOutput, error) {
	srcBucket, srcKey, versionID, err := backend.ParseCopySource(copySource)
	if err != nil {
		return "", "", nil, err
	}
	if versionID != "" {
		return "", "", nil, s3err.GetAPIError(s3err.ErrNotImplemented)
	}
	if err := b.buckets.check(ctx, srcBucket); err != nil {
		return "", "", nil, err
	}
	in.Bucket, in.Key = aws.String(srcBucket), aws.String(srcKey)
	out, err := b.GetObject(ctx, in)
	if err != nil {
		if out != nil && out.Body != nil {
			out.Body.Close()
		}
		if errors.Is(err, errNotModified) {
			return "", "", nil, s3err.GetAPIError(s3err.ErrPreconditionFailed)
		}
		return "", "", nil, err
	}
	return srcBucket, srcKey, out, nil
}

// CopyObject kopiert immer in den Layer; die Kopierquelle wird wie beim
// Lesen aufgelöst. Es wird nie innerhalb der Quelle kopiert.
func (b *Backend) CopyObject(ctx context.Context, in s3response.CopyObjectInput) (s3response.CopyObjectOutput, error) {
	dstBucket, dstKey := aws.ToString(in.Bucket), aws.ToString(in.Key)
	replace := in.MetadataDirective == types.MetadataDirectiveReplace

	srcBucket, srcKey, src, err := b.openCopySource(ctx, aws.ToString(in.CopySource), &s3.GetObjectInput{
		IfMatch:           nonEmpty(in.CopySourceIfMatch),
		IfNoneMatch:       nonEmpty(in.CopySourceIfNoneMatch),
		IfModifiedSince:   in.CopySourceIfModifiedSince,
		IfUnmodifiedSince: in.CopySourceIfUnmodifiedSince,
	})
	if err != nil {
		return s3response.CopyObjectOutput{}, err
	}
	defer src.Body.Close()
	if srcBucket == dstBucket && srcKey == dstKey && !replace {
		return s3response.CopyObjectOutput{}, s3err.GetAPIError(s3err.ErrInvalidCopyDest)
	}

	e := layer.Entry{Modified: b.now()}
	if replace {
		e.ContentType, e.ContentEncoding = aws.ToString(in.ContentType), aws.ToString(in.ContentEncoding)
		e.ContentDisposition, e.ContentLanguage = aws.ToString(in.ContentDisposition), aws.ToString(in.ContentLanguage)
		e.CacheControl, e.Expires = aws.ToString(in.CacheControl), aws.ToString(in.Expires)
		e.Metadata = in.Metadata
	} else {
		e.ContentType, e.ContentEncoding = aws.ToString(src.ContentType), aws.ToString(src.ContentEncoding)
		e.ContentDisposition, e.ContentLanguage = aws.ToString(src.ContentDisposition), aws.ToString(src.ContentLanguage)
		e.CacheControl, e.Expires = aws.ToString(src.CacheControl), aws.ToString(src.ExpiresString)
		e.Metadata = src.Metadata
	}

	algo := types.ChecksumAlgorithm(strings.ToUpper(string(in.ChecksumAlgorithm)))
	if algo == "" {
		algo = types.ChecksumAlgorithmCrc64nvme
	}
	hr, err := utils.NewHashReader(src.Body, "", hashType(algo))
	if err != nil {
		return s3response.CopyObjectOutput{}, err
	}

	check, err := b.writeCheck(ctx, dstBucket, dstKey, in.IfMatch, in.IfNoneMatch)
	if err != nil {
		return s3response.CopyObjectOutput{}, err
	}
	st, err := b.store.Stage(hr)
	if err != nil {
		return s3response.CopyObjectOutput{}, err
	}
	defer st.Discard()
	e.ETag = `"` + st.MD5 + `"`
	e.ChecksumAlgorithm, e.ChecksumType, e.Checksum = string(algo), string(types.ChecksumTypeFullObject), hr.Sum()

	e, err = b.store.Commit(dstBucket, dstKey, st, e, check)
	if err != nil {
		return s3response.CopyObjectOutput{}, err
	}
	c := entryChecksum(e)
	modified := e.Modified
	return s3response.CopyObjectOutput{CopyObjectResult: &s3response.CopyObjectResult{
		ETag: aws.String(e.ETag), LastModified: &modified, ChecksumType: c.Type,
		ChecksumCRC32: c.CRC32, ChecksumCRC32C: c.CRC32C, ChecksumCRC64NVME: c.CRC64NVME,
		ChecksumSHA1: c.SHA1, ChecksumSHA256: c.SHA256,
	}}, nil
}

var copyRangeRe = regexp.MustCompile(`^bytes=(\d+)-(\d+)$`)
