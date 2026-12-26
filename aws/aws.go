// Package aws sends signed requests to AWS services.
package aws

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"signed-go-build/digest"
)

// ErrMissing reports an object that the bucket lacks, and ErrExists a create of one that it holds.
var (
	ErrMissing = errors.New("The bucket lacks the object.")
	ErrExists  = errors.New("The bucket already holds the object.")
)

// The long-term credentials of a user lack a session token.
type Credentials struct {
	AccessKeyID, SecretAccessKey string
	SessionToken                 *string
}

type Client struct {
	Region      string
	Credentials Credentials
	HTTPClient  *http.Client
}

// OpenMetadata opens a session with the instance metadata service, and returns a function that reads a path under it.
func OpenMetadata(httpClient *http.Client) (func(path string) (string, error), error) {
	send := func(method, path, header, value string) (string, error) {
		request, err := http.NewRequest(method, "http://169.254.169.254/latest/"+path, nil)
		if err != nil {
			return "", err
		}
		request.Header.Set(header, value)
		response, err := httpClient.Do(request)
		if err != nil {
			return "", err
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		if err == nil && response.StatusCode != http.StatusOK {
			err = fmt.Errorf("The request for the instance metadata at %s answered %s.", path, response.Status)
		}
		return string(body), err
	}
	token, err := send("PUT", "api/token", "X-aws-ec2-metadata-token-ttl-seconds", "60")
	if err != nil {
		return nil, err
	}
	return func(path string) (string, error) { return send("GET", path, "X-aws-ec2-metadata-token", token) }, nil
}

// LoadCredentials takes the credentials in the environment, and otherwise those of the instance's role.
func LoadCredentials(httpClient *http.Client) (Credentials, error) {
	if id, ok := os.LookupEnv("AWS_ACCESS_KEY_ID"); ok {
		credentials := Credentials{AccessKeyID: id, SecretAccessKey: os.Getenv("AWS_SECRET_ACCESS_KEY")}
		if sessionToken, ok := os.LookupEnv("AWS_SESSION_TOKEN"); ok {
			credentials.SessionToken = &sessionToken
		}
		return credentials, nil
	}
	metadata, err := OpenMetadata(httpClient)
	if err != nil {
		return Credentials{}, err
	}
	const rolesPath = "meta-data/iam/security-credentials/"
	role, err := metadata(rolesPath)
	if err != nil {
		return Credentials{}, err
	}
	credentialsDocument, err := metadata(rolesPath + strings.TrimSpace(role))
	if err != nil {
		return Credentials{}, err
	}
	var held struct {
		AccessKeyID     string `json:"AccessKeyId"`
		SecretAccessKey string
		SessionToken    *string `json:"Token"`
	}
	if err := json.Unmarshal([]byte(credentialsDocument), &held); err != nil {
		return Credentials{}, err
	}
	return Credentials{held.AccessKeyID, held.SecretAccessKey, held.SessionToken}, nil
}

// algorithm names Signature Version 4's HMAC.
const algorithm = "AWS4-HMAC-SHA256"

// authorization returns the Signature Version 4 header of a request without a query, whose headers have
// lowercase names and include host, x-amz-date, and any other header to sign.
// https://docs.aws.amazon.com/AmazonS3/latest/API/sig-v4-header-based-auth.html
func (c Client) authorization(service, method, path, bodySHA256 string, headers map[string]string) string {
	names := slices.Sorted(maps.Keys(headers))
	canonical := method + "\n" + path + "\n\n"
	for _, name := range names {
		canonical += name + ":" + headers[name] + "\n"
	}
	signed := strings.Join(names, ";")
	canonical += "\n" + signed + "\n" + bodySHA256
	date := headers["x-amz-date"]
	scope := []string{strings.Split(date, "T")[0], c.Region, service, "aws4_request"}
	scopePath := strings.Join(scope, "/")
	key := []byte("AWS4" + c.Credentials.SecretAccessKey)
	for _, part := range append(scope, algorithm+"\n"+date+"\n"+scopePath+"\n"+digest.Of([]byte(canonical))) {
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte(part))
		key = mac.Sum(nil)
	}
	return algorithm + " Credential=" + c.Credentials.AccessKeyID + "/" + scopePath + ", SignedHeaders=" + signed +
		", Signature=" + digest.Hex(key)
}

func (c Client) send(service, method, host, path string, headers map[string]string, bodySHA256 string, body io.Reader, size int64) (*http.Response, error) {
	request, err := http.NewRequest(method, "https://"+host+path, body)
	if err != nil {
		return nil, err
	}
	request.ContentLength = size
	headers["x-amz-content-sha256"] = bodySHA256
	headers["x-amz-date"] = time.Now().UTC().Format("20060102T150405Z")
	if c.Credentials.SessionToken != nil {
		headers["x-amz-security-token"] = *c.Credentials.SessionToken
	}
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	headers["host"] = host
	request.Header.Set("Authorization", c.authorization(service, method, path, bodySHA256, headers))
	return c.HTTPClient.Do(request)
}

func newResponseError(action string, response *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
	return fmt.Errorf("The request %s answered %s with %q.", action, response.Status, body)
}

func (c Client) host(prefix string) string { return prefix + "." + c.Region + ".amazonaws.com" }

// Call sends a request of an AWS JSON protocol, whose target names the action.
func (c Client) Call(service, target string, request, reply any) error {
	body, err := json.Marshal(request)
	if err != nil {
		return err
	}
	response, err := c.send(service, "POST", c.host(service), "/",
		map[string]string{"content-type": "application/x-amz-json-1.1", "x-amz-target": target}, digest.Of(body),
		bytes.NewReader(body), int64(len(body)))
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return newResponseError(target, response)
	}
	return json.NewDecoder(response.Body).Decode(reply)
}

// The object methods take keys of letters, digits, ".", "_", "-", and "/", which a path holds as they are.
func (c Client) sendObject(method, bucket, key string, headers map[string]string, bodySHA256 string, body io.Reader, size int64) (*http.Response, error) {
	return c.send("s3", method, c.host(bucket+".s3"), "/"+key, headers, bodySHA256, body, size)
}

func (c Client) GetObject(bucket, key string) (io.ReadCloser, error) {
	response, err := c.sendObject("GET", bucket, key, map[string]string{}, digest.Of(nil), nil, 0)
	if err != nil {
		return nil, err
	}
	if response.StatusCode == http.StatusOK {
		return response.Body, nil
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound {
		return nil, ErrMissing
	}
	return nil, newResponseError("GetObject", response)
}

// PutObject writes size bytes of body, whose SHA-256 is bodySHA256. With create set, the key must be new.
func (c Client) PutObject(bucket, key string, body io.Reader, size int64, bodySHA256 string, create bool) error {
	headers := map[string]string{}
	if create {
		headers["if-none-match"] = "*"
	}
	response, err := c.sendObject("PUT", bucket, key, headers, bodySHA256, body, size)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusPreconditionFailed {
		return ErrExists
	}
	if response.StatusCode != http.StatusOK {
		return newResponseError("PutObject", response)
	}
	return nil
}
