package source

import (
	"errors"
	"net/http"
	"testing"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/versity/versitygw/s3err"
)

func respErr(status int, err error) error {
	return &awshttp.ResponseError{ResponseError: &smithyhttp.ResponseError{
		Response: &smithyhttp.Response{Response: &http.Response{StatusCode: status}}, Err: err}}
}

func TestMapError(t *testing.T) {
	is := func(code s3err.ErrorCode) func(error) bool {
		return func(err error) bool { return errors.Is(err, s3err.GetAPIError(code)) }
	}
	internal := func(err error) bool {
		var ae s3err.APIError
		return err != nil && !errors.As(err, &ae)
	}
	cases := []struct {
		name     string
		in       error
		notFound s3err.ErrorCode
		ok       func(error) bool
	}{
		{"nil", nil, s3err.ErrNoSuchKey, func(err error) bool { return err == nil }},
		{"NoSuchKey-Code", &smithy.GenericAPIError{Code: "NoSuchKey"}, s3err.ErrNoSuchKey, is(s3err.ErrNoSuchKey)},
		{"NoSuchBucket-Code", &smithy.GenericAPIError{Code: "NoSuchBucket"}, s3err.ErrNoSuchKey, is(s3err.ErrNoSuchBucket)},
		{"InvalidRange-Code", &smithy.GenericAPIError{Code: "InvalidRange"}, s3err.ErrNoSuchKey, is(s3err.ErrInvalidRange)},
		{"HEAD 404 without code (object)", respErr(404, errors.New("not found")), s3err.ErrNoSuchKey, is(s3err.ErrNoSuchKey)},
		{"HEAD 404 without code (bucket)", respErr(404, errors.New("not found")), s3err.ErrNoSuchBucket, is(s3err.ErrNoSuchBucket)},
		{"304", respErr(304, errors.New("not modified")), s3err.ErrNoSuchKey, is(s3err.ErrNotModified)},
		{"412", respErr(412, errors.New("precondition")), s3err.ErrNoSuchKey, is(s3err.ErrPreconditionFailed)},
		{"416", respErr(416, errors.New("range")), s3err.ErrNoSuchKey, is(s3err.ErrInvalidRange)},
		// AccessDenied from the source must not reach the client as AccessDenied.
		{"403 AccessDenied", &smithy.GenericAPIError{Code: "AccessDenied"}, s3err.ErrNoSuchKey, internal},
		{"500", respErr(500, errors.New("boom")), s3err.ErrNoSuchKey, internal},
		{"network error", errors.New("connection refused"), s3err.ErrNoSuchKey, internal},
		{"Guard", ErrWriteBlocked, s3err.ErrNoSuchKey, func(err error) bool { return errors.Is(err, ErrWriteBlocked) }},
	}
	for _, tc := range cases {
		if got := mapError(tc.in, tc.notFound); !tc.ok(got) {
			t.Errorf("%s: unexpected result %v", tc.name, got)
		}
	}
}
