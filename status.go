package main

import (
	"errors"
	"flag"
	"net/http"
	"os"

	"signed-go-build/githubrelease"
)

// runStatus records a commit's status at GitHub under the token in GITHUB_TOKEN.
func runStatus(arguments []string, httpClient *http.Client) error {
	flags := flag.NewFlagSet("status", flag.ContinueOnError)
	repository := flags.String("github", "", "Name the GitHub repository as OWNER/REPO.")
	commit := flags.String("commit", "", "Name the commit.")
	state := flags.String("state", "", "Give the state: error, failure, pending, or success.")
	context := flags.String("context", "", "Name what the status reports on, such as CI.")
	description := flags.String("description", "", "Describe the result in a sentence.")
	if err := flags.Parse(arguments); err != nil {
		return err
	}
	token, ok := os.LookupEnv("GITHUB_TOKEN")
	if *repository == "" || *commit == "" || *state == "" || *context == "" || *description == "" || flags.NArg() != 0 || !ok {
		return errors.New("Run the program as: signed-go-build status -github OWNER/REPO -commit COMMIT -state STATE -context CONTEXT -description TEXT with GITHUB_TOKEN set.")
	}
	return githubrelease.Client{Token: token, HTTPClient: httpClient}.CreateCommitStatus(*repository, *commit, *state, *context, *description)
}
