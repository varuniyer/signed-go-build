package signedbuild

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"signed-go-build/aws"
	"signed-go-build/aws/awsfake"
)

func TestPublishedBuildsVerify(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	fake := &awsfake.Account{Key: key, Objects: map[string][]byte{}}
	store := Store{aws.Client{Region: "us-east-2", HTTPClient: &http.Client{Transport: fake}}, "bucket", "alias/key"}
	directory := t.TempDir()
	source, target := filepath.Join(directory, "source"), filepath.Join(directory, "target")
	if err := os.WriteFile(source, []byte("content"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Latest("tool"); !errors.Is(err, aws.ErrMissing) {
		t.Fatalf("The unpublished build answered %v.", err)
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

	fake.Objects["/"+fileKey(statement)] = []byte("changed")
	changed := filepath.Join(directory, "changed")
	if err := store.Download(statement, changed); err == nil {
		t.Error("A changed file was accepted.")
	}
	if _, err := os.Stat(changed); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("A changed file reached its path: %v.", err)
	}

	latestJSON := fake.Objects["/tool/latest"]
	var object struct{ Statement, Signature []byte }
	if err := json.Unmarshal(latestJSON, &object); err != nil {
		t.Fatal(err)
	}
	object.Statement = []byte(strings.Replace(string(object.Statement), "second", "forged", 1))
	if fake.Objects["/tool/latest"], err = json.Marshal(object); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Latest("tool"); err == nil {
		t.Error("A changed statement was accepted.")
	}
	fake.Objects["/other/latest"] = latestJSON
	if _, err := store.Latest("other"); err == nil {
		t.Error("Another build's statement was accepted.")
	}
}
