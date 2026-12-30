// Package sigv4 makes the Authorization header of AWS's Signature Version 4.
package sigv4

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"slices"
	"strings"
)

// algorithm names Signature Version 4's HMAC.
const algorithm = "AWS4-HMAC-SHA256"

// Authorization returns the header of a request without a query, whose headers have lowercase names and include
// host, x-amz-date, and any other header to sign. bodySHA256 is the body's SHA-256 in hex.
// https://docs.aws.amazon.com/AmazonS3/latest/API/sig-v4-header-based-auth.html
func Authorization(accessKeyID, secretAccessKey, region, service, method, path, bodySHA256 string, headers map[string]string) string {
	names := slices.Sorted(maps.Keys(headers))
	canonical := method + "\n" + path + "\n\n"
	for _, name := range names {
		canonical += name + ":" + headers[name] + "\n"
	}
	signed := strings.Join(names, ";")
	canonical += "\n" + signed + "\n" + bodySHA256
	date := headers["x-amz-date"]
	scope := []string{strings.Split(date, "T")[0], region, service, "aws4_request"}
	scopePath := strings.Join(scope, "/")
	canonicalSHA256 := sha256.Sum256([]byte(canonical))
	key := []byte("AWS4" + secretAccessKey)
	for _, part := range append(scope, algorithm+"\n"+date+"\n"+scopePath+"\n"+hex.EncodeToString(canonicalSHA256[:])) {
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte(part))
		key = mac.Sum(nil)
	}
	return algorithm + " Credential=" + accessKeyID + "/" + scopePath + ", SignedHeaders=" + signed + ", Signature=" + hex.EncodeToString(key)
}
