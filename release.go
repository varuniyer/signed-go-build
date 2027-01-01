package main

import (
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"path/filepath"

	"signed-go-build/aws"
	"signed-go-build/githubrelease"
)

func createReleaseIfAppInstalled(client aws.Client, release githubrelease.Release) error {
	token, ok, err := githubrelease.RepositoryToken(client, release.Repository, "contents")
	if err != nil {
		return err
	}
	if !ok {
		log.Printf("No GitHub App is set up for %s, so it takes no release.", release.Repository)
		return nil
	}
	return githubrelease.Client{Token: token, HTTPClient: client.HTTPClient}.CreateRelease(release)
}

func runRelease(arguments []string, httpClient *http.Client) error {
	flags := flag.NewFlagSet("release", flag.ContinueOnError)
	region := flags.String("region", "", "Name the AWS region of the GitHub App's key.")
	repository := flags.String("github", "", "Name the GitHub repository as OWNER/REPO.")
	dependenciesPath := flags.String("dependencies", "", "Name the file of \"dependency DEPENDENCY VERSION\" lines.")
	var assets []githubrelease.Asset
	flags.Func("asset", "Name a file to attach to the release.", func(file string) error {
		content, err := os.ReadFile(file)
		assets = append(assets, githubrelease.Asset{Name: filepath.Base(file), Content: content})
		return err
	})
	if err := flags.Parse(arguments); err != nil {
		return err
	}
	if *region == "" || *repository == "" || *dependenciesPath == "" || flags.NArg() == 0 {
		return errors.New("Run the program as: signed-go-build release -region R -github OWNER/REPO -dependencies FILE [-asset FILE] CLONE...")
	}
	dependencies, err := os.ReadFile(*dependenciesPath)
	if err != nil {
		return err
	}
	credentials, err := aws.LoadCredentials(httpClient)
	if err != nil {
		return err
	}
	return createReleaseIfAppInstalled(aws.Client{Region: *region, Credentials: credentials, HTTPClient: httpClient}, githubrelease.Release{Repository: *repository, Clones: flags.Args(), Dependencies: string(dependencies), Assets: assets})
}
