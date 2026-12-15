package overlay

import (
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/versity/versitygw/s3api/middlewares"
	"github.com/versity/versitygw/s3api/utils"
	"github.com/versity/versitygw/s3err"
	"github.com/versity/versitygw/s3response"

	"github.com/bjalbor/s3-layer-proxy/internal/layer"
)

// Multipart uploads run entirely in the layer.

const minPartSize = 5 << 20 // except for the last part

var (
	errNoSuchUpload = s3err.GetAPIError(s3err.ErrNoSuchUpload)
	uploadIDRe      = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

func (b *Backend) ValidateUploadID(id string) error {
	if !uploadIDRe.MatchString(id) {
		return errNoSuchUpload
	}
	return nil
}

// upload loads an upload and checks that it belongs to bucket/key.
func (b *Backend) upload(id, bucket, key string) (layer.Upload, error) {
	u, ok, err := b.store.GetUpload(id)
	if err != nil {
		return layer.Upload{}, err
	}
	if !ok || u.Bucket != bucket || u.Key != key {
		return layer.Upload{}, errNoSuchUpload
	}
	return u, nil
}

func mapUploadErr(err error) error {
	if errors.Is(err, layer.ErrNoSuchUpload) {
		return errNoSuchUpload
	}
	return err
}

func (b *Backend) CreateMultipartUpload(_ context.Context, in s3response.CreateMultipartUploadInput) (s3response.InitiateMultipartUploadResult, error) {
	algo := types.ChecksumAlgorithm(strings.ToUpper(string(in.ChecksumAlgorithm)))
	ctype := in.ChecksumType
	if algo != "" && ctype == "" {
		ctype = types.ChecksumTypeComposite
		if algo == types.ChecksumAlgorithmCrc64nvme {
			ctype = types.ChecksumTypeFullObject
		}
	}
	if ctype != "" && algo == "" {
		return s3response.InitiateMultipartUploadResult{}, s3err.GetAPIError(s3err.ErrInvalidRequest)
	}
	// CRC64NVME exists only as FULL_OBJECT, the SHA variants only as COMPOSITE.
	if algo == types.ChecksumAlgorithmCrc64nvme && ctype == types.ChecksumTypeComposite ||
		strings.HasPrefix(string(algo), "SHA") && ctype == types.ChecksumTypeFullObject {
		return s3response.InitiateMultipartUploadResult{}, s3err.GetAPIError(s3err.ErrInvalidRequest)
	}

	u, err := b.store.CreateUpload(aws.ToString(in.Bucket), aws.ToString(in.Key), layer.Entry{
		ContentType:        aws.ToString(in.ContentType),
		ContentEncoding:    aws.ToString(in.ContentEncoding),
		ContentDisposition: aws.ToString(in.ContentDisposition),
		ContentLanguage:    aws.ToString(in.ContentLanguage),
		CacheControl:       aws.ToString(in.CacheControl),
		Expires:            aws.ToString(in.Expires),
		Metadata:           in.Metadata,
		ChecksumAlgorithm:  string(algo),
		ChecksumType:       string(ctype),
	}, b.now())
	if err != nil {
		return s3response.InitiateMultipartUploadResult{}, err
	}
	return s3response.InitiateMultipartUploadResult{Bucket: u.Bucket, Key: u.Key, UploadId: u.ID}, nil
}

// partChecksumAlgo determines the checksum algorithm of a part: the
// algorithm of the upload is binding; a deviating part is rejected.
func partChecksumAlgo(u layer.Upload, partAlgo types.ChecksumAlgorithm) (types.ChecksumAlgorithm, error) {
	uploadAlgo := types.ChecksumAlgorithm(u.Template.ChecksumAlgorithm)
	partAlgo = types.ChecksumAlgorithm(strings.ToUpper(string(partAlgo)))
	if uploadAlgo != "" && partAlgo != "" && partAlgo != uploadAlgo {
		return "", s3err.GetChecksumTypeMismatchErr(uploadAlgo, partAlgo)
	}
	if uploadAlgo != "" {
		return uploadAlgo, nil
	}
	return partAlgo, nil
}

func (b *Backend) UploadPart(_ context.Context, in *s3.UploadPartInput) (*s3.UploadPartOutput, error) {
	u, err := b.upload(aws.ToString(in.UploadId), aws.ToString(in.Bucket), aws.ToString(in.Key))
	if err != nil {
		return nil, err
	}

	headerAlgo, expected := in.ChecksumAlgorithm, ""
	for _, c := range []struct {
		v *string
		a types.ChecksumAlgorithm
	}{
		{in.ChecksumCRC32, types.ChecksumAlgorithmCrc32}, {in.ChecksumCRC32C, types.ChecksumAlgorithmCrc32c},
		{in.ChecksumCRC64NVME, types.ChecksumAlgorithmCrc64nvme}, {in.ChecksumSHA1, types.ChecksumAlgorithmSha1},
		{in.ChecksumSHA256, types.ChecksumAlgorithmSha256},
	} {
		if c.v != nil {
			headerAlgo, expected = c.a, *c.v
			break
		}
	}
	chRdr, trailing := in.Body.(middlewares.ChecksumReader)
	trailing = trailing && chRdr.Algorithm() != ""
	if trailing {
		headerAlgo = types.ChecksumAlgorithm(chRdr.Algorithm())
	}
	algo, err := partChecksumAlgo(u, headerAlgo)
	if err != nil {
		return nil, err
	}

	var body io.Reader = in.Body
	var hr *utils.HashReader
	if algo != "" && !trailing {
		if hr, err = utils.NewHashReader(body, expected, hashType(algo)); err != nil {
			return nil, err
		}
		body = hr
	}
	st, err := b.store.Stage(body)
	if err != nil {
		return nil, err
	}
	defer st.Discard()

	sum := ""
	switch {
	case trailing:
		sum = chRdr.Checksum()
	case hr != nil:
		sum = hr.Sum()
	}
	p, err := b.store.CommitPart(u.ID, aws.ToInt32(in.PartNumber), st,
		layer.Part{ETag: `"` + st.MD5 + `"`, Checksum: sum, Modified: b.now()})
	if err != nil {
		return nil, mapUploadErr(err)
	}
	out := &s3.UploadPartOutput{ETag: aws.String(p.ETag)}
	c := partChecksum(algo, p.Checksum)
	out.ChecksumCRC32, out.ChecksumCRC32C, out.ChecksumCRC64NVME, out.ChecksumSHA1, out.ChecksumSHA256 =
		c.CRC32, c.CRC32C, c.CRC64NVME, c.SHA1, c.SHA256
	return out, nil
}

func partChecksum(algo types.ChecksumAlgorithm, sum string) s3response.Checksum {
	c := s3response.Checksum{Algorithm: algo}
	if sum != "" {
		c.SetSum(algo, &sum)
	}
	return c
}

func (b *Backend) UploadPartCopy(ctx context.Context, in *s3.UploadPartCopyInput) (s3response.CopyPartResult, error) {
	u, err := b.upload(aws.ToString(in.UploadId), aws.ToString(in.Bucket), aws.ToString(in.Key))
	if err != nil {
		return s3response.CopyPartResult{}, err
	}

	var rng *string
	var wantLen int64 = -1
	if r := aws.ToString(in.CopySourceRange); r != "" {
		m := copyRangeRe.FindStringSubmatch(r)
		if m == nil {
			return s3response.CopyPartResult{}, s3err.GetAPIError(s3err.ErrInvalidRange)
		}
		start, _ := strconv.ParseInt(m[1], 10, 64)
		end, _ := strconv.ParseInt(m[2], 10, 64)
		if end < start {
			return s3response.CopyPartResult{}, s3err.GetAPIError(s3err.ErrInvalidRange)
		}
		rng, wantLen = &r, end-start+1
	}

	_, _, src, err := b.openCopySource(ctx, aws.ToString(in.CopySource), &s3.GetObjectInput{
		Range:             rng,
		IfMatch:           nonEmpty(in.CopySourceIfMatch),
		IfNoneMatch:       nonEmpty(in.CopySourceIfNoneMatch),
		IfModifiedSince:   in.CopySourceIfModifiedSince,
		IfUnmodifiedSince: in.CopySourceIfUnmodifiedSince,
	})
	if err != nil {
		return s3response.CopyPartResult{}, err
	}
	defer src.Body.Close()
	// The range must lie entirely within the source object (GET would truncate it).
	if wantLen >= 0 && aws.ToInt64(src.ContentLength) != wantLen {
		return s3response.CopyPartResult{}, s3err.GetAPIError(s3err.ErrInvalidRange)
	}

	algo := types.ChecksumAlgorithm(u.Template.ChecksumAlgorithm)
	var body io.Reader = src.Body
	var hr *utils.HashReader
	if algo != "" {
		if hr, err = utils.NewHashReader(body, "", hashType(algo)); err != nil {
			return s3response.CopyPartResult{}, err
		}
		body = hr
	}
	st, err := b.store.Stage(body)
	if err != nil {
		return s3response.CopyPartResult{}, err
	}
	defer st.Discard()
	sum := ""
	if hr != nil {
		sum = hr.Sum()
	}
	p, err := b.store.CommitPart(u.ID, aws.ToInt32(in.PartNumber), st,
		layer.Part{ETag: `"` + st.MD5 + `"`, Checksum: sum, Modified: b.now()})
	if err != nil {
		return s3response.CopyPartResult{}, mapUploadErr(err)
	}
	c := partChecksum(algo, p.Checksum)
	return s3response.CopyPartResult{ETag: aws.String(p.ETag), LastModified: p.Modified,
		ChecksumCRC32: c.CRC32, ChecksumCRC32C: c.CRC32C, ChecksumCRC64NVME: c.CRC64NVME,
		ChecksumSHA1: c.SHA1, ChecksumSHA256: c.SHA256}, nil
}

func (b *Backend) ListParts(_ context.Context, in *s3.ListPartsInput) (s3response.ListPartsResult, error) {
	u, err := b.upload(aws.ToString(in.UploadId), aws.ToString(in.Bucket), aws.ToString(in.Key))
	if err != nil {
		return s3response.ListPartsResult{}, err
	}
	maxParts := 1000
	if in.MaxParts != nil && *in.MaxParts >= 0 && *in.MaxParts < 1000 {
		maxParts = int(*in.MaxParts)
	}
	marker := 0
	if m := aws.ToString(in.PartNumberMarker); m != "" {
		marker, _ = strconv.Atoi(m)
	}
	nrs := sortedPartNumbers(u)
	res := s3response.ListPartsResult{
		Bucket: u.Bucket, Key: u.Key, UploadID: u.ID, MaxParts: maxParts, PartNumberMarker: marker,
		ChecksumAlgorithm: types.ChecksumAlgorithm(u.Template.ChecksumAlgorithm),
		ChecksumType:      types.ChecksumType(u.Template.ChecksumType),
		StorageClass:      types.StorageClassStandard,
	}
	for _, nr := range nrs {
		if int(nr) <= marker {
			continue
		}
		if len(res.Parts) == maxParts {
			res.IsTruncated = true
			break
		}
		p := u.Parts[nr]
		part := s3response.Part{PartNumber: int(nr), ETag: p.ETag, Size: p.Size, LastModified: p.Modified}
		c := partChecksum(types.ChecksumAlgorithm(u.Template.ChecksumAlgorithm), p.Checksum)
		part.ChecksumCRC32, part.ChecksumCRC32C, part.ChecksumCRC64NVME, part.ChecksumSHA1, part.ChecksumSHA256 =
			c.CRC32, c.CRC32C, c.CRC64NVME, c.SHA1, c.SHA256
		res.Parts = append(res.Parts, part)
		res.NextPartNumberMarker = int(nr)
	}
	return res, nil
}

func sortedPartNumbers(u layer.Upload) []int32 {
	nrs := make([]int32, 0, len(u.Parts))
	for nr := range u.Parts {
		nrs = append(nrs, nr)
	}
	sort.Slice(nrs, func(i, j int) bool { return nrs[i] < nrs[j] })
	return nrs
}

func (b *Backend) AbortMultipartUpload(_ context.Context, in *s3.AbortMultipartUploadInput) error {
	u, err := b.upload(aws.ToString(in.UploadId), aws.ToString(in.Bucket), aws.ToString(in.Key))
	if err != nil {
		return err
	}
	return mapUploadErr(b.store.DeleteUpload(u.ID))
}

func (b *Backend) CompleteMultipartUpload(ctx context.Context, in *s3.CompleteMultipartUploadInput) (s3response.CompleteMultipartUploadResult, string, error) {
	var none s3response.CompleteMultipartUploadResult
	u, err := b.upload(aws.ToString(in.UploadId), aws.ToString(in.Bucket), aws.ToString(in.Key))
	if err != nil {
		return none, "", err
	}
	if in.MultipartUpload == nil || len(in.MultipartUpload.Parts) == 0 {
		return none, "", s3err.GetAPIError(s3err.ErrMalformedXML)
	}
	parts := in.MultipartUpload.Parts
	algo := types.ChecksumAlgorithm(u.Template.ChecksumAlgorithm)
	ctype := types.ChecksumType(u.Template.ChecksumType)

	// check the order first (like AWS), then the individual parts.
	for i := 1; i < len(parts); i++ {
		if aws.ToInt32(parts[i].PartNumber) <= aws.ToInt32(parts[i-1].PartNumber) {
			return none, "", s3err.GetAPIError(s3err.ErrInvalidPartOrder)
		}
	}
	nrs := make([]int32, 0, len(parts))
	sizes := make([]int64, 0, len(parts))
	var md5s, sums []byte
	for i, cp := range parts {
		nr := aws.ToInt32(cp.PartNumber)
		p, ok := u.Parts[nr]
		if !ok || strings.Trim(aws.ToString(cp.ETag), `"`) != strings.Trim(p.ETag, `"`) {
			return none, "", s3err.GetAPIError(s3err.ErrInvalidPart)
		}
		if i < len(parts)-1 && p.Size < minPartSize {
			return none, "", s3err.GetAPIError(s3err.ErrEntityTooSmall)
		}
		if given := completedPartChecksum(cp, algo); given != "" && p.Checksum != "" && given != p.Checksum {
			return none, "", s3err.GetAPIError(s3err.ErrInvalidPart)
		}
		raw, err := hex.DecodeString(strings.Trim(p.ETag, `"`))
		if err != nil {
			return none, "", fmt.Errorf("part-etag %q: %w", p.ETag, err)
		}
		md5s = append(md5s, raw...)
		if ctype == types.ChecksumTypeComposite {
			raw, err := base64.StdEncoding.DecodeString(p.Checksum)
			if err != nil || p.Checksum == "" {
				return none, "", s3err.GetAPIError(s3err.ErrInvalidPart)
			}
			sums = append(sums, raw...)
		}
		nrs = append(nrs, nr)
		sizes = append(sizes, p.Size)
	}

	// Checksum of the object: FULL_OBJECT is computed over the data while
	// concatenating (default CRC64NVME, like AWS), COMPOSITE from the parts.
	if algo == "" {
		algo, ctype = types.ChecksumAlgorithmCrc64nvme, types.ChecksumTypeFullObject
	}
	var hr *utils.HashReader
	var hrErr error
	wrap := func(r io.Reader) io.Reader {
		if ctype != types.ChecksumTypeFullObject {
			return r
		}
		hr, hrErr = utils.NewHashReader(r, completeObjectChecksum(in, algo), hashType(algo))
		if hrErr != nil {
			return r
		}
		return hr
	}

	check, err := b.writeCheck(ctx, u.Bucket, u.Key, in.IfMatch, in.IfNoneMatch)
	if err != nil {
		return none, "", err
	}
	st, err := b.store.ConcatParts(u, nrs, wrap)
	if err != nil {
		return none, "", err
	}
	defer st.Discard()
	if hrErr != nil {
		return none, "", hrErr
	}

	sum := ""
	if hr != nil {
		sum = hr.Sum()
	} else {
		h, err := utils.NewHash(hashType(algo))
		if err != nil {
			return none, "", err
		}
		h.Write(sums)
		sum = fmt.Sprintf("%s-%d", utils.Base64SumString(h.Sum(nil)), len(nrs))
	}
	etagSum := md5.Sum(md5s)
	e := u.Template
	e.ETag = fmt.Sprintf(`"%s-%d"`, hex.EncodeToString(etagSum[:]), len(nrs))
	e.Modified = b.now()
	e.ChecksumAlgorithm, e.ChecksumType, e.Checksum = string(algo), string(ctype), sum
	e.PartSizes = sizes

	e, err = b.store.Commit(u.Bucket, u.Key, st, e, check)
	if err != nil {
		return none, "", err
	}
	_ = b.store.DeleteUpload(u.ID)

	c := entryChecksum(e)
	res := s3response.CompleteMultipartUploadResult{
		Bucket: aws.String(u.Bucket), Key: aws.String(u.Key), ETag: aws.String(e.ETag),
		ChecksumType:  &c.Type,
		ChecksumCRC32: c.CRC32, ChecksumCRC32C: c.CRC32C, ChecksumCRC64NVME: c.CRC64NVME,
		ChecksumSHA1: c.SHA1, ChecksumSHA256: c.SHA256,
	}
	return res, "", nil
}

func completedPartChecksum(cp types.CompletedPart, algo types.ChecksumAlgorithm) string {
	switch algo {
	case types.ChecksumAlgorithmCrc32:
		return aws.ToString(cp.ChecksumCRC32)
	case types.ChecksumAlgorithmCrc32c:
		return aws.ToString(cp.ChecksumCRC32C)
	case types.ChecksumAlgorithmCrc64nvme:
		return aws.ToString(cp.ChecksumCRC64NVME)
	case types.ChecksumAlgorithmSha1:
		return aws.ToString(cp.ChecksumSHA1)
	case types.ChecksumAlgorithmSha256:
		return aws.ToString(cp.ChecksumSHA256)
	}
	return ""
}

// completeObjectChecksum returns a checksum of the whole object sent with the
// complete request (only meaningful for FULL_OBJECT).
func completeObjectChecksum(in *s3.CompleteMultipartUploadInput, algo types.ChecksumAlgorithm) string {
	switch algo {
	case types.ChecksumAlgorithmCrc32:
		return aws.ToString(in.ChecksumCRC32)
	case types.ChecksumAlgorithmCrc32c:
		return aws.ToString(in.ChecksumCRC32C)
	case types.ChecksumAlgorithmCrc64nvme:
		return aws.ToString(in.ChecksumCRC64NVME)
	}
	return ""
}

func (b *Backend) ListMultipartUploads(_ context.Context, in *s3.ListMultipartUploadsInput) (s3response.ListMultipartUploadsResult, error) {
	bucket := aws.ToString(in.Bucket)
	prefix, delim := aws.ToString(in.Prefix), aws.ToString(in.Delimiter)
	keyMarker, idMarker := aws.ToString(in.KeyMarker), aws.ToString(in.UploadIdMarker)
	maxUploads := 1000
	if in.MaxUploads != nil && *in.MaxUploads >= 0 && *in.MaxUploads < 1000 {
		maxUploads = int(*in.MaxUploads)
	}
	uploads, err := b.store.ListUploads(bucket)
	if err != nil {
		return s3response.ListMultipartUploadsResult{}, err
	}
	res := s3response.ListMultipartUploadsResult{
		Bucket: bucket, Prefix: prefix, Delimiter: delim, KeyMarker: keyMarker,
		UploadIDMarker: idMarker, MaxUploads: maxUploads,
	}
	// With UploadIdMarker set the list starts after this upload of the
	// KeyMarker key, otherwise after all uploads of the KeyMarker key.
	pastMarker := idMarker == ""
	seenPrefix := map[string]bool{}
	count := 0
	for _, u := range uploads {
		if !strings.HasPrefix(u.Key, prefix) {
			continue
		}
		if keyMarker != "" {
			if u.Key < keyMarker || (u.Key == keyMarker && idMarker == "") {
				continue
			}
			if u.Key == keyMarker && !pastMarker {
				if u.ID == idMarker {
					pastMarker = true
				}
				continue
			}
		}
		if delim != "" {
			if i := strings.Index(u.Key[len(prefix):], delim); i >= 0 {
				g := u.Key[:len(prefix)+i+len(delim)]
				if seenPrefix[g] {
					continue
				}
				if count == maxUploads {
					res.IsTruncated = true
					break
				}
				seenPrefix[g] = true
				res.CommonPrefixes = append(res.CommonPrefixes, s3response.CommonPrefix{Prefix: g})
				res.NextKeyMarker, res.NextUploadIDMarker = u.Key, u.ID
				count++
				continue
			}
		}
		if count == maxUploads {
			res.IsTruncated = true
			break
		}
		res.Uploads = append(res.Uploads, s3response.Upload{
			Key: u.Key, UploadID: u.ID, Initiated: u.Initiated, StorageClass: types.StorageClassStandard,
			ChecksumAlgorithm: types.ChecksumAlgorithm(u.Template.ChecksumAlgorithm),
			ChecksumType:      types.ChecksumType(u.Template.ChecksumType),
		})
		res.NextKeyMarker, res.NextUploadIDMarker = u.Key, u.ID
		count++
	}
	if !res.IsTruncated {
		res.NextKeyMarker, res.NextUploadIDMarker = "", ""
	}
	return res, nil
}
