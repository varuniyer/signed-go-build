package aws

import (
	"strings"
	"testing"
)

// The request, keys, and signature are AWS's published example of a GET of an S3 object.
func TestAuthorizationMatchesAWSExample(t *testing.T) {
	const emptyBodySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	header := Client{Region: "us-east-1", Credentials: Credentials{AccessKeyID: "AKIAIOSFODNN7EXAMPLE",
		SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"}}.authorization("s3", "GET", "/test.txt", emptyBodySHA256, map[string]string{
		"host": "examplebucket.s3.amazonaws.com", "range": "bytes=0-9", "x-amz-content-sha256": emptyBodySHA256, "x-amz-date": "20130524T000000Z"})
	if !strings.HasSuffix(header, "Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41") {
		t.Errorf("The header is %s.", header)
	}
}
