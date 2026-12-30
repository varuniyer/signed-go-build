package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"regexp"
	"runtime/debug"
	"strings"
	"time"

	"signed-go-build/aws"
	"signed-go-build/signedbuild"
)

const usage = "Run the program as: signed-go-build publish|fetch -region R -bucket B -key K -name N [flags] FILE, or as signed-go-build release, status, or ci"

// An outOfDateError asks the caller to run the build's pipeline.
type outOfDateError struct{ error }

// whyOutOfDate returns why the statement's build has to be built again, or "" for one that is up to date.
func whyOutOfDate(statement signedbuild.Statement, head *string, versions map[string]string, notBefore *time.Time) string {
	if head != nil && statement.Commit != *head {
		return fmt.Sprintf("It was built from the commit %s, and the head is %s.", statement.Commit, *head)
	}
	for name, version := range versions {
		if statement.Versions[name] != version {
			return fmt.Sprintf("It was built with the %s version %q, and the current one is %q.", name, statement.Versions[name], version)
		}
	}
	if notBefore != nil && statement.Built.Before(*notBefore) {
		return fmt.Sprintf("It was built at %s, before %s.", statement.Built.Format(time.RFC3339), notBefore.Format(time.RFC3339))
	}
	return ""
}

// mainHead returns the commit at the head of the main branch of the CodeCommit repository.
func mainHead(client aws.Client, repository string) (string, error) {
	var branch struct {
		Branch struct{ CommitId string }
	}
	err := client.Call("codecommit", "CodeCommit_20150413.GetBranch", map[string]string{"repositoryName": repository, "branchName": "main"}, &branch)
	return branch.Branch.CommitId, err
}

// readProgramCommit returns the commit that the running program was built from, which its statements record.
func readProgramCommit() (string, error) {
	settings := map[string]string{}
	if information, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range information.Settings {
			settings[setting.Key] = setting.Value
		}
	}
	if settings["vcs.revision"] == "" || settings["vcs.modified"] != "false" {
		return "", errors.New("The program must be built by go build from a clean checkout, which records its commit.")
	}
	return settings["vcs.revision"], nil
}

func run(arguments []string, httpClient *http.Client) error {
	if len(arguments) > 0 && arguments[0] == "release" {
		return runRelease(arguments[1:], httpClient)
	}
	if len(arguments) > 0 && arguments[0] == "status" {
		return runStatus(arguments[1:], httpClient)
	}
	if len(arguments) > 0 && arguments[0] == "ci" {
		return runCI(arguments[1:], httpClient)
	}
	if len(arguments) == 0 || (arguments[0] != "publish" && arguments[0] != "fetch") {
		return errors.New(usage)
	}
	flags := flag.NewFlagSet(arguments[0], flag.ContinueOnError)
	region := flags.String("region", "", "Name the AWS region.")
	bucket := flags.String("bucket", "", "Name the bucket of the builds.")
	key := flags.String("key", "", "Name the KMS key alias of the build's repository.")
	name := flags.String("name", "", "Name the build.")
	commit := flags.String("commit", "", "Name the commit that publish's file was built from.")
	var repository *string
	flags.Func("repository", "Name the CodeCommit repository whose main branch fetch compares.", func(repositoryName string) error {
		repository = &repositoryName
		return nil
	})
	var notBefore *time.Time
	flags.Func("not-before", "Give the earliest build time that fetch accepts, in RFC 3339.", func(text string) error {
		built, err := time.Parse(time.RFC3339, text)
		notBefore = &built
		return err
	})
	versions := map[string]string{}
	flags.Func("version", "Give a tool's version as NAME=VERSION. Each command needs the go version.", func(assignment string) error {
		tool, version, ok := strings.Cut(assignment, "=")
		if !ok {
			return errors.New("A version takes the form NAME=VERSION.")
		}
		versions[tool] = version
		return nil
	})
	if err := flags.Parse(arguments[1:]); err != nil {
		return err
	}
	if *region == "" || *bucket == "" || *key == "" || !regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`).MatchString(*name) || flags.NArg() != 1 {
		return errors.New(usage)
	}
	if versions["go"] == "" {
		return errors.New("The program needs -version go=VERSION.")
	}
	var err error
	if versions["signed-go-build"], err = readProgramCommit(); err != nil {
		return err
	}
	credentials, err := aws.LoadCredentials(httpClient)
	if err != nil {
		return err
	}
	store := signedbuild.Store{Client: aws.Client{Region: *region, Credentials: credentials, HTTPClient: httpClient}, Bucket: *bucket, KeyAlias: *key}
	if arguments[0] == "publish" {
		if *commit == "" {
			return errors.New("The publish command needs -commit.")
		}
		return store.Publish(signedbuild.Statement{Name: *name, Commit: *commit, Versions: versions,
			Built: time.Now().UTC().Truncate(time.Second)}, flags.Arg(0))
	}
	var head *string
	if repository != nil {
		headCommit, err := mainHead(store.Client, *repository)
		if err != nil {
			return err
		}
		head = &headCommit
	}
	statement, err := store.Latest(*name)
	if errors.Is(err, aws.ErrMissing) {
		return outOfDateError{fmt.Errorf("The build %s has yet to be published.", *name)}
	}
	if err != nil {
		return err
	}
	if reason := whyOutOfDate(statement, head, versions, notBefore); reason != "" {
		return outOfDateError{fmt.Errorf("The build %s is out of date. %s", *name, reason)}
	}
	return store.Download(statement, flags.Arg(0))
}

func main() {
	log.SetFlags(0)
	err := run(os.Args[1:], http.DefaultClient)
	if err == nil {
		return
	}
	log.Print(err)
	if _, ok := errors.AsType[outOfDateError](err); ok {
		os.Exit(3)
	}
	os.Exit(1)
}
