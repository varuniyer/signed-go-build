package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"signed-go-build/aws"
)

func TestCompileAndArchiveTakeTheRootAndInitPrograms(t *testing.T) {
	clone := filepath.Join(t.TempDir(), "project")
	for name, content := range map[string]string{
		"go.mod": "module project\ngo 1.27\n", "library.go": "package project\n",
		"init/go.mod": "module project/init\ngo 1.27\n", "init/starter/main.go": "package main\nfunc main() {}\n",
	} {
		path := filepath.Join(clone, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	programs := t.TempDir()
	if rootPackageName, err := compile(clone, programs); err != nil || rootPackageName != "project" {
		t.Fatalf("The compile named the root package %q with the error %v.", rootPackageName, err)
	}
	archive, err := archivePrograms(programs)
	if err != nil {
		t.Fatal(err)
	}
	decompressor, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for reader := tar.NewReader(decompressor); ; {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, header.Name)
	}
	if !slices.Equal(names, []string{"starter"}) {
		t.Errorf("The archive holds %q.", names)
	}
}

type answering func(*http.Request) (*http.Response, error)

func (a answering) RoundTrip(request *http.Request) (*http.Response, error) { return a(request) }

func TestWaitForResultReturnsTheRecordedResult(t *testing.T) {
	for result, passes := range map[string]bool{"passed": true, "failed": false} {
		recorded := false
		client := aws.Client{Region: "r", HTTPClient: &http.Client{Transport: answering(func(request *http.Request) (*http.Response, error) {
			status := http.StatusNotFound
			if recorded && strings.HasSuffix(request.URL.Path, "/run-"+result) {
				status = http.StatusOK
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(""))}, nil
		})}}
		err := waitForResult(client, "bucket", "run-", func() { recorded = true })
		if (err == nil) != passes || !recorded {
			t.Errorf("The result %s gave %v.", result, err)
		}
	}
}
