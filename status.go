package main

import (
	"errors"
	"flag"
	"log"
	"net/http"

	"signed-go-build/aws"
	"signed-go-build/githubrelease"
)

func recordStatusIfAppInstalled(client aws.Client, repository, commit, state, context, description string) error {
	token, ok, err := githubrelease.RepositoryToken(client, repository, "statuses")
	if err != nil {
		return err
	}
	if !ok {
		log.Printf("No GitHub App is set up for %s, so the commit takes no status.", repository)
		return nil
	}
	return githubrelease.Client{Token: token, HTTPClient: client.HTTPClient}.CreateCommitStatus(repository, commit, state, context, description)
}

func runStatus(arguments []string, httpClient *http.Client) error {
	flags := flag.NewFlagSet("status", flag.ContinueOnError)
	region := flags.String("region", "", "Name the AWS region of the GitHub App's key.")
	repository := flags.String("github", "", "Name the GitHub repository as OWNER/REPO.")
	commit := flags.String("commit", "", "Name the commit.")
	state := flags.String("state", "", "Give the state: error, failure, pending, or success.")
	context := flags.String("context", "", "Name what the status reports on, such as CI.")
	description := flags.String("description", "", "Describe the result in a sentence.")
	if err := flags.Parse(arguments); err != nil {
		return err
	}
	if *region == "" || *repository == "" || *commit == "" || *state == "" || *context == "" || *description == "" || flags.NArg() != 0 {
		return errors.New("Run the program as: signed-go-build status -region R -github OWNER/REPO -commit COMMIT -state STATE -context CONTEXT -description TEXT")
	}
	credentials, err := aws.LoadCredentials(httpClient)
	if err != nil {
		return err
	}
	return recordStatusIfAppInstalled(aws.Client{Region: *region, Credentials: credentials, HTTPClient: httpClient}, *repository, *commit, *state, *context, *description)
}
