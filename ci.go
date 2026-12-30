package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"signed-go-build/aws"
	"signed-go-build/digest"
	"signed-go-build/githubrelease"
	"signed-go-build/signedbuild"
)

// goDirectory receives the newest Go, where the unprivileged user of a repository's check can run it.
const goDirectory = "/usr/local/go"

// command returns a command in the directory that writes to this program's log, under the added environment.
func command(directory string, environment []string, name string, arguments ...string) *exec.Cmd {
	c := exec.Command(name, arguments...)
	c.Dir, c.Env, c.Stdout, c.Stderr = directory, append(os.Environ(), environment...), os.Stdout, os.Stderr
	return c
}

// trimmedOutput returns what the command writes to its standard output, without the surrounding space.
func trimmedOutput(c *exec.Cmd) (string, error) {
	c.Stdout = nil
	written, err := c.Output()
	return strings.TrimSpace(string(written)), err
}

// compile builds the clone's programs into the directory and returns the name of the clone's root package, which is
// empty for a root without Go files. A program's module stands at the clone's root, and an init's in init/. They
// import only the standard library and library modules beside the clone, so the compile runs with module downloads off.
func compile(clone, directory string) (string, error) {
	environment := []string{"CGO_ENABLED=0", "GOPROXY=off", "GOFLAGS=-trimpath -buildvcs=false"}
	if _, err := os.Stat(filepath.Join(clone, "init", "go.mod")); err == nil {
		if err := command(filepath.Join(clone, "init"), environment, "go", "build", "-o", directory+"/", "./...").Run(); err != nil {
			return "", err
		}
	}
	rootPackageName, err := trimmedOutput(command(clone, environment, "go", "list", "-e", "-f", "{{.Name}}", "."))
	if err != nil || rootPackageName != "main" {
		return rootPackageName, err
	}
	return rootPackageName, command(clone, environment, "go", "build", "-o", filepath.Join(directory, filepath.Base(clone)), ".").Run()
}

// The archive holds the files of the head commit alone, whatever the working tree adds.
func archiveSource(clone string) ([]byte, error) {
	archiving := command(clone, nil, "git", "archive", "--format=tar.gz", "--prefix="+filepath.Base(clone)+"/", "HEAD")
	archiving.Stdout = nil
	return archiving.Output()
}

// archivePrograms returns a gzip-compressed tar of the directory's files, each executable and owned by root.
func archivePrograms(directory string) ([]byte, error) {
	var archive bytes.Buffer
	compressor := gzip.NewWriter(&archive)
	writer := tar.NewWriter(compressor)
	files, err := os.ReadDir(directory)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, errors.New("The repository compiled to zero programs.")
	}
	for _, file := range files {
		content, err := os.ReadFile(filepath.Join(directory, file.Name()))
		if err != nil {
			return nil, err
		}
		if err := writer.WriteHeader(&tar.Header{Name: file.Name(), Mode: 0o755, Size: int64(len(content))}); err != nil {
			return nil, err
		}
		if _, err := writer.Write(content); err != nil {
			return nil, err
		}
	}
	if err := errors.Join(writer.Close(), compressor.Close()); err != nil {
		return nil, err
	}
	return archive.Bytes(), nil
}

// waitForResult returns once the test instance records that the check passed, and fails when it records a failure.
// The instance's shutdown timer bounds the wait.
func waitForResult(client aws.Client, bucket, prefix string, pause func()) error {
	for {
		for _, result := range []string{"passed", "failed"} {
			body, err := client.GetObject(bucket, prefix+result)
			if errors.Is(err, aws.ErrMissing) {
				continue
			}
			if err != nil {
				return err
			}
			body.Close()
			if result == "failed" {
				return errors.New("The repository's check failed, so the build stops before publishing.")
			}
			return nil
		}
		pause()
	}
}

// runCI runs one job of a repository's CI on its own instance, from a clone of the repository's main branch, whose
// directory has the repository's name. The test job records a result, which the build job waits for.
func runCI(arguments []string, httpClient *http.Client) error {
	const usage = "Run the program as: signed-go-build ci build|test -region R -bucket B -key K -clone DIR, with -github and -token-parameter for build"
	if len(arguments) == 0 || (arguments[0] != "build" && arguments[0] != "test") {
		return errors.New(usage)
	}
	job := arguments[0]
	flags := flag.NewFlagSet("ci "+job, flag.ContinueOnError)
	region := flags.String("region", "", "Name the AWS region.")
	bucket := flags.String("bucket", "", "Name the bucket of the builds.")
	key := flags.String("key", "", "Name the KMS key alias of the repository.")
	clone := flags.String("clone", "", "Name the clone of the repository.")
	github := flags.String("github", "", "Name the GitHub repository as OWNER/REPO.")
	tokenParameter := flags.String("token-parameter", "", "Name the Parameter Store parameter of the GitHub token.")
	if err := flags.Parse(arguments[1:]); err != nil {
		return err
	}
	if *region == "" || *bucket == "" || *key == "" || *clone == "" ||
		(job == "build" && (*github == "" || *tokenParameter == "")) {
		return errors.New(usage)
	}
	repository := filepath.Base(*clone)
	programCommit, err := readProgramCommit()
	if err != nil {
		return err
	}
	commit, err := trimmedOutput(command(*clone, nil, "git", "rev-parse", "HEAD"))
	if err != nil {
		return err
	}
	response, err := httpClient.Get("https://go.dev/VERSION?m=text")
	if err != nil {
		return err
	}
	defer response.Body.Close()
	// The first line names the release.
	lines := bufio.NewScanner(response.Body)
	if !lines.Scan() || response.StatusCode != http.StatusOK || !strings.HasPrefix(lines.Text(), "go") {
		return errors.Join(fmt.Errorf("go.dev answered %s without a Go release.", response.Status), lines.Err())
	}
	goVersion := lines.Text()
	versions := map[string]string{"go": goVersion, "signed-go-build": programCommit}
	credentials, err := aws.LoadCredentials(httpClient)
	if err != nil {
		return err
	}
	store := signedbuild.Store{Client: aws.Client{Region: *region, Credentials: credentials, HTTPClient: httpClient}, Bucket: *bucket, KeyAlias: *key}
	latest, err := store.Latest(repository)
	if err != nil && !errors.Is(err, aws.ErrMissing) {
		return err
	}
	if err == nil && whyOutOfDate(latest, &commit, versions, nil) == "" {
		log.Printf("The signed build of %s is up to date, so this instance has nothing to do.", repository)
		return nil
	}
	goRoot, err := trimmedOutput(command("/", []string{"GOTOOLCHAIN=" + goVersion}, "go", "env", "GOROOT"))
	if err != nil {
		return err
	}
	if err := command("/", nil, "cp", "-r", goRoot, goDirectory).Run(); err != nil {
		return fmt.Errorf("The copy of %s to %s failed: %w", goRoot, goDirectory, err)
	}
	os.Setenv("PATH", goDirectory+"/bin:"+os.Getenv("PATH"))
	os.Setenv("GOTOOLCHAIN", "local")
	metadata, err := aws.OpenMetadata(httpClient)
	if err != nil {
		return err
	}
	buildRun, err := metadata("meta-data/tags/instance/BuildRun")
	if err != nil {
		return err
	}
	resultPrefix := "test-results/" + buildRun + "/" + goVersion + "-" + commit + "-"
	work, err := os.MkdirTemp("", "ci")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	if job == "test" {
		// A canceled go run would leave the check running, so the check is built and then run.
		program := filepath.Join(work, "check")
		failure := command(*clone, nil, "go", "build", "-o", program, "./check").Run()
		if failure == nil {
			failure = command(*clone, nil, program).Run()
		}
		return errors.Join(failure, store.Client.PutObject(*bucket, resultPrefix+map[bool]string{true: "passed", false: "failed"}[failure == nil], bytes.NewReader(nil), 0, digest.Of(nil), false))
	}
	programs := filepath.Join(work, "programs")
	if err := os.Mkdir(programs, 0o755); err != nil {
		return err
	}
	rootPackageName, err := compile(*clone, programs)
	if err != nil {
		return err
	}
	compiled, err := os.ReadDir(programs)
	if err != nil {
		return err
	}
	var archive []byte
	archiveName := repository + "-linux-arm64.tar.gz"
	if len(compiled) == 0 && rootPackageName != "" && rootPackageName != "main" {
		archiveName = repository + "-source.tar.gz"
		archive, err = archiveSource(*clone)
	} else {
		archive, err = archivePrograms(programs)
	}
	if err != nil {
		return err
	}
	archiveFile := filepath.Join(work, archiveName)
	if err := os.WriteFile(archiveFile, archive, 0o644); err != nil {
		return err
	}
	if err := waitForResult(store.Client, *bucket, resultPrefix, func() { time.Sleep(30 * time.Second) }); err != nil {
		return err
	}
	if err := store.Publish(signedbuild.Statement{Name: repository, Commit: commit, Versions: versions,
		Built: time.Now().UTC().Truncate(time.Second)}, archiveFile); err != nil {
		return err
	}
	var held struct{ Parameters []struct{ Value string } }
	if err := store.Client.Call("ssm", "AmazonSSM.GetParameters", map[string]any{"Names": []string{*tokenParameter}, "WithDecryption": true}, &held); err != nil {
		return err
	}
	if len(held.Parameters) == 0 {
		log.Printf("Parameter Store lacks a GitHub token, so the job stops after publishing the build.")
		return nil
	}
	return githubrelease.Client{Token: held.Parameters[0].Value, HTTPClient: httpClient}.CreateRelease(githubrelease.Release{
		Repository:   *github,
		Clones:       []string{*clone},
		Dependencies: "dependency Go " + versions["go"] + "\ndependency signed-go-build " + versions["signed-go-build"] + "\n",
		Assets: []githubrelease.Asset{{Name: archiveName, Content: archive},
			{Name: "SHA256SUMS", Content: []byte(digest.Of(archive) + "  " + archiveName + "\n")}},
	})
}
