package githubrelease

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"signed-go-build/aws"
	"signed-go-build/aws/awsfake"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (r roundTrip) RoundTrip(request *http.Request) (*http.Response, error) { return r(request) }

// verifyWebToken returns an error unless the key signed the JSON Web Token and GitHub would take its claims.
func verifyWebToken(key *rsa.PublicKey, token string) error {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return fmt.Errorf("the token has %d parts", len(parts))
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return err
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], signature); err != nil {
		return err
	}
	var header struct{ Alg string }
	var claims struct {
		Iss      string
		Iat, Exp int64
	}
	for i, into := range []any{&header, &claims} {
		content, err := base64.RawURLEncoding.DecodeString(parts[i])
		if err != nil {
			return err
		}
		if err := json.Unmarshal(content, into); err != nil {
			return err
		}
	}
	if now := time.Now().Unix(); header.Alg != "RS256" || claims.Iss != "client" || claims.Iat > now || claims.Exp <= now || claims.Exp > now+600 {
		return fmt.Errorf("the token holds %+v and %+v", header, claims)
	}
	return nil
}

func TestRepositoryTokenAsksForOneRepositoryUnderTheAppsSignature(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	for _, testCase := range []struct {
		name              string
		parameters        map[string]string
		repository, token string
	}{
		{"a repository of the installation", map[string]string{AppClientIDParameter: "client"}, "owner/installed", "installation-token"},
		{"a repository outside the installation", map[string]string{AppClientIDParameter: "client"}, "owner/other", ""},
		{"an account without an App", nil, "owner/installed", ""},
	} {
		client := aws.Client{Region: "r", HTTPClient: &http.Client{Transport: roundTrip(func(request *http.Request) (*http.Response, error) {
			if request.Header.Get("x-amz-target") == "AmazonSSM.GetParameters" {
				return (&awsfake.Account{Parameters: testCase.parameters}).RoundTrip(request)
			}
			var body []byte
			if request.Body != nil {
				if body, err = io.ReadAll(request.Body); err != nil {
					return nil, err
				}
			}
			answer := func(status int, content string) (*http.Response, error) {
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(content))}, nil
			}
			if request.Header.Get("x-amz-target") == "TrentService.Sign" {
				var signRequest struct {
					KeyId, MessageType, SigningAlgorithm string
					Message                              []byte
				}
				if err := json.Unmarshal(body, &signRequest); err != nil {
					return nil, err
				}
				if signRequest.KeyId != AppKeyAlias || signRequest.MessageType != "RAW" || signRequest.SigningAlgorithm != "RSASSA_PKCS1_V1_5_SHA_256" {
					t.Errorf("KMS was asked to sign with %+v.", signRequest)
				}
				digest := sha256.Sum256(signRequest.Message)
				signature, err := rsa.SignPKCS1v15(nil, key, crypto.SHA256, digest[:])
				if err != nil {
					return nil, err
				}
				content, err := json.Marshal(map[string][]byte{"Signature": signature})
				if err != nil {
					return nil, err
				}
				return answer(http.StatusOK, string(content))
			}
			if err := verifyWebToken(&key.PublicKey, strings.TrimPrefix(request.Header.Get("Authorization"), "Bearer ")); err != nil {
				t.Errorf("GitHub would refuse %s %s: %v", request.Method, request.URL, err)
			}
			switch request.Method + " " + request.URL.String() {
			case "GET https://api.github.com/repos/owner/installed/installation":
				return answer(http.StatusOK, `{"id":123456789012}`)
			case "POST https://api.github.com/app/installations/123456789012/access_tokens":
				if string(body) != `{"permissions":{"contents":"write"},"repositories":["installed"]}` {
					t.Errorf("The request for a token is %s.", body)
				}
				return answer(http.StatusCreated, `{"token":"installation-token"}`)
			}
			return answer(http.StatusNotFound, `{}`)
		})}}
		if token, ok, err := RepositoryToken(client, testCase.repository, "contents"); err != nil || ok != (testCase.token != "") || token != testCase.token {
			t.Errorf("For %s, RepositoryToken returned %q, %v, and %v.", testCase.name, token, ok, err)
		}
	}
}
