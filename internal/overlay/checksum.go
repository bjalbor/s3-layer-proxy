package overlay

import (
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/versity/versitygw/s3api/utils"
	"github.com/versity/versitygw/s3response"

	"github.com/bjalbor/s3-layer-proxy/internal/layer"
)

// requestedChecksum determines the algorithm and, if given, the expected value
// from the x-amz-checksum-* headers of a PUT. Without them CRC64NVME is
// computed (like AWS and the posix backend of versitygw).
func requestedChecksum(in s3response.PutObjectInput) (types.ChecksumAlgorithm, string) {
	for _, c := range []struct {
		value *string
		algo  types.ChecksumAlgorithm
	}{
		{in.ChecksumCRC32, types.ChecksumAlgorithmCrc32},
		{in.ChecksumCRC32C, types.ChecksumAlgorithmCrc32c},
		{in.ChecksumSHA1, types.ChecksumAlgorithmSha1},
		{in.ChecksumSHA256, types.ChecksumAlgorithmSha256},
		{in.ChecksumCRC64NVME, types.ChecksumAlgorithmCrc64nvme},
		{in.ChecksumSHA512, types.ChecksumAlgorithm("SHA512")},
		{in.ChecksumMD5, types.ChecksumAlgorithm("MD5")},
		{in.ChecksumXXHASH64, types.ChecksumAlgorithm("XXHASH64")},
		{in.ChecksumXXHASH3, types.ChecksumAlgorithm("XXHASH3")},
		{in.ChecksumXXHASH128, types.ChecksumAlgorithm("XXHASH128")},
	} {
		if c.value != nil {
			return c.algo, *c.value
		}
	}
	if in.ChecksumAlgorithm != "" {
		return types.ChecksumAlgorithm(strings.ToUpper(string(in.ChecksumAlgorithm))), ""
	}
	return types.ChecksumAlgorithmCrc64nvme, ""
}

func hashType(algo types.ChecksumAlgorithm) utils.HashType {
	return utils.HashType(strings.ToLower(string(algo)))
}

// entryChecksum returns the stored checksum in versitygw format.
func entryChecksum(e layer.Entry) s3response.Checksum {
	c := s3response.Checksum{
		Algorithm: types.ChecksumAlgorithm(e.ChecksumAlgorithm),
		Type:      types.ChecksumType(e.ChecksumType),
	}
	if e.Checksum != "" {
		v := e.Checksum
		c.SetSum(c.Algorithm, &v)
	}
	return c
}

func setHeadChecksum(out *s3.HeadObjectOutput, e layer.Entry) {
	c := entryChecksum(e)
	out.ChecksumType = c.Type
	out.ChecksumCRC32, out.ChecksumCRC32C, out.ChecksumCRC64NVME = c.CRC32, c.CRC32C, c.CRC64NVME
	out.ChecksumSHA1, out.ChecksumSHA256 = c.SHA1, c.SHA256
}

func setGetChecksum(out *s3.GetObjectOutput, e layer.Entry) {
	c := entryChecksum(e)
	out.ChecksumType = c.Type
	out.ChecksumCRC32, out.ChecksumCRC32C, out.ChecksumCRC64NVME = c.CRC32, c.CRC32C, c.CRC64NVME
	out.ChecksumSHA1, out.ChecksumSHA256 = c.SHA1, c.SHA256
}

func setPutChecksum(out *s3response.PutObjectOutput, e layer.Entry) {
	c := entryChecksum(e)
	out.ChecksumType = c.Type
	out.ChecksumCRC32, out.ChecksumCRC32C, out.ChecksumCRC64NVME = c.CRC32, c.CRC32C, c.CRC64NVME
	out.ChecksumSHA1, out.ChecksumSHA256, out.ChecksumSHA512 = c.SHA1, c.SHA256, c.SHA512
	out.ChecksumMD5, out.ChecksumXXHASH64, out.ChecksumXXHASH3, out.ChecksumXXHASH128 = c.MD5, c.XXHASH64, c.XXHASH3, c.XXHASH128
}
