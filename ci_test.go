package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"signed-go-build/aws"
	"signed-go-build/aws/awsfake"
	"signed-go-build/signedbuild"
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
		if state, _ := commitStatus(err); state != map[bool]string{true: "success", false: "failure"}[passes] {
			t.Errorf("The result %s gave the state %s.", result, state)
		}
	}
}

func TestModuleStoreTakesTheBucketAndTheKeyThatTheModulesStackRecords(t *testing.T) {
	account := &awsfake.Account{Parameters: map[string]string{"/signed-go-build/library/bucket": "library-bucket", "/signed-go-build/library/key": "alias/library",
		"/signed-go-build/half/bucket": "half-bucket"}}
	client := aws.Client{Region: "us-east-2", HTTPClient: &http.Client{Transport: account}}
	storeOfModule, err := moduleStore(client, "library")
	if err != nil || storeOfModule.Bucket != "library-bucket" || storeOfModule.KeyAlias != "alias/library" {
		t.Errorf("The module's store is %q under %q with the error %v.", storeOfModule.Bucket, storeOfModule.KeyAlias, err)
	}
	for _, module := range []string{"half", "absent"} {
		if _, err := moduleStore(client, module); err == nil {
			t.Errorf("The module %s gave a store without both parameters.", module)
		}
	}
}

// libraryFiles holds the content and the mode of each file of the library that the tests commit.
var libraryFiles = map[string]struct {
	content string
	mode    os.FileMode
}{
	"go.mod": {"module library\ngo 1.27\n", 0o644}, "library.go": {"package library\n", 0o644},
	"inner/inner.go": {"package inner\n", 0o644}, "inner/script": {"", 0o755},
}

// commitLibrary makes a git repository named library with one commit of libraryFiles, and returns its directory.
func commitLibrary(t *testing.T) string {
	clone := filepath.Join(t.TempDir(), "library")
	for name, file := range libraryFiles {
		path := filepath.Join(clone, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(file.content), file.mode); err != nil {
			t.Fatal(err)
		}
	}
	for _, arguments := range [][]string{{"init", "-q", "-b", "main"}, {"add", "."},
		{"-c", "user.name=test", "-c", "user.email=test@example.org", "commit", "-q", "-m", "Add the library"}} {
		git := exec.Command("git", append([]string{"-C", clone}, arguments...)...)
		git.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull)
		if written, err := git.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed with %v and wrote %s.", arguments, err, written)
		}
	}
	return clone
}

// requireLibraryFiles fails unless the directory holds libraryFiles under the library's name.
func requireLibraryFiles(t *testing.T, directory string) {
	t.Helper()
	for name, file := range libraryFiles {
		path := filepath.Join(directory, "library", name)
		unpacked, err := os.Stat(path)
		if err != nil || unpacked.Mode().Perm() != file.mode {
			t.Errorf("The unpacked %s has the mode %v with the error %v.", name, unpacked, err)
		}
		if content, err := os.ReadFile(path); err != nil || string(content) != file.content {
			t.Errorf("The unpacked %s holds %q with the error %v.", name, content, err)
		}
	}
}

func TestALibraryCompilesToNoProgramAndItsSourceUnpacksUnderItsName(t *testing.T) {
	clone := commitLibrary(t)
	programs := t.TempDir()
	rootPackageName, err := compile(clone, programs)
	compiled, _ := os.ReadDir(programs)
	if err != nil || rootPackageName != "library" || len(compiled) != 0 {
		t.Fatalf("The compile named the root package %q and made %d programs with the error %v.", rootPackageName, len(compiled), err)
	}
	if err := os.WriteFile(filepath.Join(clone, "uncommitted"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	archive, err := archiveSource(clone)
	if err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	if err := unpackSource(bytes.NewReader(archive), directory, "library"); err != nil {
		t.Fatal(err)
	}
	requireLibraryFiles(t, directory)
	if _, err := os.Stat(filepath.Join(directory, "library", "uncommitted")); !os.IsNotExist(err) {
		t.Errorf("The archive holds a file outside the commit: %v.", err)
	}
	if err := unpackSource(bytes.NewReader(archive), directory, "library"); err == nil {
		t.Error("An unpack over the unpacked files succeeded.")
	}
}

func TestUnpackSourceRefusesMembersOutsideTheLibrary(t *testing.T) {
	for _, member := range []tar.Header{
		{Name: "starter", Typeflag: tar.TypeReg, Mode: 0o755},
		{Name: "other/file.go", Typeflag: tar.TypeReg, Mode: 0o644},
		{Name: "library/../../escaped", Typeflag: tar.TypeReg, Mode: 0o644},
		{Name: "/library/absolute", Typeflag: tar.TypeReg, Mode: 0o644},
		{Name: "library/link", Typeflag: tar.TypeSymlink, Linkname: "/etc"},
	} {
		var archive bytes.Buffer
		compressor := gzip.NewWriter(&archive)
		writer := tar.NewWriter(compressor)
		if err := writer.WriteHeader(&member); err != nil {
			t.Fatal(err)
		}
		writer.Close()
		compressor.Close()
		directory := filepath.Join(t.TempDir(), "sources")
		if err := os.Mkdir(directory, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := unpackSource(&archive, directory, "library"); err == nil {
			t.Errorf("The member %q was accepted.", member.Name)
		}
		for _, searched := range []string{directory, filepath.Dir(directory)} {
			if entries, err := os.ReadDir(searched); err != nil || len(entries) != map[string]int{directory: 0, filepath.Dir(directory): 1}[searched] {
				t.Errorf("The member %q left %d entries in %s with the error %v.", member.Name, len(entries), searched, err)
			}
		}
	}
}

func TestFetchModuleWaitsForTheSignedBuildOfTheHead(t *testing.T) {
	clone := commitLibrary(t)
	archive, err := archiveSource(clone)
	if err != nil {
		t.Fatal(err)
	}
	archiveFile := filepath.Join(t.TempDir(), "library-source.tar.gz")
	if err := os.WriteFile(archiveFile, archive, 0o644); err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	account := &awsfake.Account{Key: key, Objects: map[string][]byte{}, Heads: map[string]string{"library": "head"},
		Parameters: map[string]string{"/signed-go-build/library/bucket": "bucket", "/signed-go-build/library/key": "alias/key"}}
	store := signedbuild.Store{Client: aws.Client{Region: "us-east-2", HTTPClient: &http.Client{Transport: account}}, Bucket: "bucket", KeyAlias: "alias/key"}
	toolVersions := map[string]string{"go": "go1.27.5", "signed-go-build": "program"}
	published := []signedbuild.Statement{
		{Name: "library", Commit: "earlier", Versions: toolVersions},
		{Name: "library", Commit: "head", Versions: map[string]string{"go": "go1.27.4", "signed-go-build": "program"}},
		{Name: "library", Commit: "head", Versions: toolVersions},
	}
	pauses := 0
	directory := t.TempDir()
	commit, err := fetchModule(store.Client, "library", toolVersions, t.TempDir(), directory, func() {
		if _, err := os.Stat(filepath.Join(directory, "library")); !os.IsNotExist(err) {
			t.Errorf("The source was unpacked before the pause %d: %v.", pauses, err)
		}
		if err := store.Publish(published[pauses], archiveFile); err != nil {
			t.Fatal(err)
		}
		pauses++
	})
	if err != nil || commit != "head" || pauses != 3 {
		t.Fatalf("The fetch returned the commit %q after %d pauses with the error %v.", commit, pauses, err)
	}
	requireLibraryFiles(t, directory)

	for path := range account.Objects {
		if !strings.HasSuffix(path, "/latest") {
			account.Objects[path] = []byte("changed")
		}
	}
	changed := t.TempDir()
	if _, err := fetchModule(store.Client, "library", toolVersions, t.TempDir(), changed, func() { t.Fatal("The fetch paused over a changed file.") }); err == nil {
		t.Error("A changed source archive was accepted.")
	}
	if entries, err := os.ReadDir(changed); err != nil || len(entries) != 0 {
		t.Errorf("A changed source archive left %d entries with the error %v.", len(entries), err)
	}
}

func TestCommitStatusReportsAStoppedJobAsAnError(t *testing.T) {
	if state, _ := commitStatus(fmt.Errorf("The compile failed: %w", errors.New("exit status 1"))); state != "error" {
		t.Errorf("A stopped job gave the state %s.", state)
	}
}

func TestReplaceModulesNamesTheDirectoriesBesideTheClone(t *testing.T) {
	const pinned = "module example.com/owner/server\n\ngo 1.27\n\nrequire (\n\texample.com/other/absent v1.3.1\n\texample.com/owner/library v0.0.0-1-a\n)\n"
	const line = "\nreplace example.com/owner/library => ../library\n"
	const short = "module short\n\nrequire library v0.0.0\n\nreplace library => ../library\n"
	for held, expected := range map[string]string{pinned: pinned + line, pinned + line: pinned + line, short: short} {
		directory := t.TempDir()
		for name, content := range map[string]string{"server": held, "library": "module example.com/owner/library\n"} {
			if err := os.Mkdir(filepath.Join(directory, name), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(directory, name, "go.mod"), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		clone := filepath.Join(directory, "server")
		if err := replaceModules(clone); err != nil {
			t.Fatal(err)
		}
		if written, err := os.ReadFile(filepath.Join(clone, "go.mod")); err != nil || string(written) != expected {
			t.Errorf("replaceModules wrote %q with the error %v, and the test expected %q.", written, err, expected)
		}
	}
}
