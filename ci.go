package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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

// Every member of the archive must be a directory or a file under the module's name.
func unpackSource(archive io.Reader, directory, module string) error {
	decompressor, err := gzip.NewReader(archive)
	if err != nil {
		return err
	}
	for reader := tar.NewReader(decompressor); ; {
		header, err := reader.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		path := filepath.Join(directory, header.Name)
		switch {
		case header.Typeflag == tar.TypeXGlobalHeader:
			// git archive writes a global header with the commit's ID before the files.
		case !filepath.IsLocal(header.Name) || !strings.HasPrefix(header.Name, module+"/"):
			err = fmt.Errorf("The source archive of %s holds %q, which lies outside %s/.", module, header.Name, module)
		case header.Typeflag == tar.TypeDir:
			err = os.MkdirAll(path, 0o755)
		case header.Typeflag == tar.TypeReg:
			if err = os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				break
			}
			var file *os.File
			if file, err = os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, header.FileInfo().Mode().Perm()); err == nil {
				_, err = io.Copy(file, reader)
				err = errors.Join(err, file.Close())
			}
		default:
			err = fmt.Errorf("The source archive of %s holds %q, which is neither a file nor a directory.", module, header.Name)
		}
		if err != nil {
			return err
		}
	}
}

func moduleStore(client aws.Client, module string) (signedbuild.Store, error) {
	bucket, key := "/signed-go-build/"+module+"/bucket", "/signed-go-build/"+module+"/key"
	var held struct {
		Parameters []struct{ Name, Value string }
	}
	if err := client.Call("ssm", "AmazonSSM.GetParameters", map[string]any{"Names": []string{bucket, key}}, &held); err != nil {
		return signedbuild.Store{}, err
	}
	values := map[string]string{}
	for _, parameter := range held.Parameters {
		values[parameter.Name] = parameter.Value
	}
	if values[bucket] == "" || values[key] == "" {
		return signedbuild.Store{}, fmt.Errorf("Parameter Store lacks %s or %s.", bucket, key)
	}
	return signedbuild.Store{Client: client, Bucket: values[bucket], KeyAlias: values[key]}, nil
}

// fetchModule returns the commit of the module's source, which it unpacks into the directory once the module's signed
// build is that of the head of its main branch.
func fetchModule(client aws.Client, module string, toolVersions map[string]string, work, directory string, pause func()) (string, error) {
	store, err := moduleStore(client, module)
	if err != nil {
		return "", err
	}
	for {
		// A push to the module during the wait moves its head, which a read before the wait would miss.
		head, err := mainHead(store.Client, module)
		if err != nil {
			return "", err
		}
		reason := "It has yet to be published."
		statement, err := store.Latest(module)
		if err == nil {
			reason = whyOutOfDate(statement, &head, toolVersions, nil)
		} else if !errors.Is(err, aws.ErrMissing) {
			return "", err
		}
		if reason != "" {
			log.Printf("The signed build of the module %s is out of date, so this instance waits for it. %s", module, reason)
			pause()
			continue
		}
		downloaded := filepath.Join(work, module+"-source.tar.gz")
		if err := store.Download(statement, downloaded); err != nil {
			return "", err
		}
		archive, err := os.Open(downloaded)
		if err != nil {
			return "", err
		}
		defer archive.Close()
		return statement.Commit, unpackSource(archive, directory, module)
	}
}

// replaceModules has the clone's go.mod replace a required module whose last path element names a module's directory
// beside the clone with that directory, unless go.mod replaces it already.
func replaceModules(clone string) error {
	file := filepath.Join(clone, "go.mod")
	content, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	text := string(content)
	for _, required := range regexp.MustCompile(`(?m)^(?:require)?[ \t]+(\S+/([^/\s]+)) v\S+`).FindAllStringSubmatch(text, -1) {
		module, name := required[1], required[2]
		if _, err := os.Stat(filepath.Join(filepath.Dir(clone), name, "go.mod")); err == nil && !strings.Contains(text, module+" =>") {
			text += "\nreplace " + module + " => ../" + name + "\n"
		}
	}
	return os.WriteFile(file, []byte(text), 0o644)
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

var errCheckFailed = errors.New("The repository's check failed, so the build stops before publishing.")

// commitStatus returns the state and the description that the build job records at GitHub for its result.
func commitStatus(failure error) (state, description string) {
	switch {
	case failure == nil:
		return "success", "The check passed, and the signed build is published."
	case errors.Is(failure, errCheckFailed):
		return "failure", "The check failed, so nothing is published."
	}
	return "error", "The build job stopped before it finished."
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
				return errCheckFailed
			}
			return nil
		}
		pause()
	}
}

// runCI runs one job of a repository's CI on its own instance, from a clone of main whose directory has the
// repository's name. The test job records a result, which the build job waits for. Both jobs take each -module, a
// library module, from its signed build. A build job that holds a GitHub token records its result at GitHub.
func runCI(arguments []string, httpClient *http.Client) (jobFailure error) {
	const usage = "Run the program as: signed-go-build ci build|test -region R -bucket B -key K -clone DIR [-module M]..., with -github and -token-parameter for build"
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
	var modules []string
	flags.Func("module", "Name a library module that the clone's go.mod requires, by its CodeCommit repository.", func(module string) error {
		modules = append(modules, module)
		return nil
	})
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
	toolVersions := map[string]string{"go": goVersion, "signed-go-build": programCommit}
	versions := maps.Clone(toolVersions)
	credentials, err := aws.LoadCredentials(httpClient)
	if err != nil {
		return err
	}
	store := signedbuild.Store{Client: aws.Client{Region: *region, Credentials: credentials, HTTPClient: httpClient}, Bucket: *bucket, KeyAlias: *key}
	// An up-to-date build holds each module's head as it stands now. fetchModule waits for a build, and reads the head
	// again after each pause.
	for _, module := range modules {
		if versions[module], err = mainHead(store.Client, module); err != nil {
			return err
		}
	}
	latest, err := store.Latest(repository)
	if err != nil && !errors.Is(err, aws.ErrMissing) {
		return err
	}
	if err == nil && whyOutOfDate(latest, &commit, versions, nil) == "" {
		log.Printf("The signed build of %s is up to date, so this instance has nothing to do.", repository)
		return nil
	}
	var held struct{ Parameters []struct{ Value string } }
	if job == "build" {
		if err := store.Client.Call("ssm", "AmazonSSM.GetParameters", map[string]any{"Names": []string{*tokenParameter}, "WithDecryption": true}, &held); err != nil {
			return err
		}
		if len(held.Parameters) == 1 {
			defer func() {
				state, description := commitStatus(jobFailure)
				jobFailure = errors.Join(jobFailure, githubrelease.Client{Token: held.Parameters[0].Value, HTTPClient: httpClient}.CreateCommitStatus(*github, commit, state, "CI", description))
			}()
		}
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
	work, err := os.MkdirTemp("", "ci")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	pause := func() { time.Sleep(30 * time.Second) }
	resultPrefix := "test-results/" + buildRun + "/" + goVersion + "-" + commit + "-"
	dependencies := "dependency Go " + versions["go"] + "\ndependency signed-go-build " + versions["signed-go-build"] + "\n"
	for _, module := range modules {
		if versions[module], err = fetchModule(store.Client, module, toolVersions, work, filepath.Dir(*clone), pause); err != nil {
			return err
		}
		resultPrefix += versions[module] + "-"
		dependencies += "dependency " + module + " " + versions[module] + "\n"
	}
	if err := replaceModules(*clone); err != nil {
		return err
	}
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
	if err := waitForResult(store.Client, *bucket, resultPrefix, pause); err != nil {
		return err
	}
	if err := store.Publish(signedbuild.Statement{Name: repository, Commit: commit, Versions: versions,
		Built: time.Now().UTC().Truncate(time.Second)}, archiveFile); err != nil {
		return err
	}
	if len(held.Parameters) == 0 {
		log.Printf("Parameter Store lacks a GitHub token, so the job stops after publishing the build.")
		return nil
	}
	return githubrelease.Client{Token: held.Parameters[0].Value, HTTPClient: httpClient}.CreateRelease(githubrelease.Release{
		Repository:   *github,
		Clones:       []string{*clone},
		Dependencies: dependencies,
		Assets: []githubrelease.Asset{{Name: archiveName, Content: archive},
			{Name: "SHA256SUMS", Content: []byte(digest.Of(archive) + "  " + archiveName + "\n")}},
	})
}
