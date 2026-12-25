package signedpackage

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"verity-disk-builder/aws"
)

// A fakeAWS answers KMS with one key and S3 with the objects it holds.
type fakeAWS struct {
	key     *ecdsa.PrivateKey
	objects map[string][]byte
}

func (f *fakeAWS) RoundTrip(request *http.Request) (*http.Response, error) {
	var body []byte
	if request.Body != nil {
		var err error
		if body, err = io.ReadAll(request.Body); err != nil {
			return nil, err
		}
	}
	answer := func(status int, content []byte) (*http.Response, error) {
		return &http.Response{StatusCode: status, Status: http.StatusText(status), Body: io.NopCloser(bytes.NewReader(content))}, nil
	}
	switch request.Header.Get("x-amz-target") {
	case "TrentService.Sign":
		var signRequest struct{ Message []byte }
		if err := json.Unmarshal(body, &signRequest); err != nil {
			return nil, err
		}
		signature, err := ecdsa.SignASN1(rand.Reader, f.key, signRequest.Message)
		if err != nil {
			return nil, err
		}
		content, err := json.Marshal(map[string][]byte{"Signature": signature})
		if err != nil {
			return nil, err
		}
		return answer(http.StatusOK, content)
	case "TrentService.GetPublicKey":
		public, err := x509.MarshalPKIXPublicKey(&f.key.PublicKey)
		if err != nil {
			return nil, err
		}
		content, err := json.Marshal(map[string][]byte{"PublicKey": public})
		if err != nil {
			return nil, err
		}
		return answer(http.StatusOK, content)
	}
	held, ok := f.objects[request.URL.Path]
	if request.Method == "PUT" {
		if ok && request.Header.Get("if-none-match") == "*" {
			return answer(http.StatusPreconditionFailed, nil)
		}
		f.objects[request.URL.Path] = body
		return answer(http.StatusOK, nil)
	}
	if !ok {
		return answer(http.StatusNotFound, nil)
	}
	return answer(http.StatusOK, held)
}

func TestPublishedPackagesVerify(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeAWS{key, map[string][]byte{}}
	store := Store{aws.Client{Region: "us-east-2", HTTPClient: &http.Client{Transport: fake}}, "bucket", "alias/key"}
	directory := t.TempDir()
	source, target := filepath.Join(directory, "source"), filepath.Join(directory, "target")
	if err := os.WriteFile(source, []byte("content"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Latest("tool"); !errors.Is(err, aws.ErrMissing) {
		t.Fatalf("The unpublished package answered %v.", err)
	}
	// The second publish finds the file's key taken, which it accepts.
	for _, commit := range []string{"first", "second"} {
		if err := store.Publish(Statement{Name: "tool", Commit: commit}, source); err != nil {
			t.Fatal(err)
		}
	}
	statement, err := store.Latest("tool")
	if err != nil || statement.Commit != "second" {
		t.Fatalf("The latest statement is %+v with the error %v.", statement, err)
	}
	if err := store.Download(statement, target); err != nil {
		t.Fatal(err)
	}
	if content, err := os.ReadFile(target); err != nil || string(content) != "content" {
		t.Errorf("The download holds %q with the error %v.", content, err)
	}

	fake.objects["/"+fileKey(statement)] = []byte("changed")
	changed := filepath.Join(directory, "changed")
	if err := store.Download(statement, changed); err == nil {
		t.Error("A changed file was accepted.")
	}
	if _, err := os.Stat(changed); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("A changed file reached its path: %v.", err)
	}

	latestJSON := fake.objects["/tool/latest"]
	var object struct{ Statement, Signature []byte }
	if err := json.Unmarshal(latestJSON, &object); err != nil {
		t.Fatal(err)
	}
	object.Statement = []byte(strings.Replace(string(object.Statement), "second", "forged", 1))
	if fake.objects["/tool/latest"], err = json.Marshal(object); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Latest("tool"); err == nil {
		t.Error("A changed statement was accepted.")
	}
	fake.objects["/other/latest"] = latestJSON
	if _, err := store.Latest("other"); err == nil {
		t.Error("Another package's statement was accepted.")
	}
}
