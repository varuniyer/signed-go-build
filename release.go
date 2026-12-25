package main

import (
	"errors"
	"flag"
	"net/http"
	"os"
	"path/filepath"

	"signed-go-build/githubrelease"
)

// runRelease publishes a GitHub release under the token in GITHUB_TOKEN.
func runRelease(arguments []string, httpClient *http.Client) error {
	flags := flag.NewFlagSet("release", flag.ContinueOnError)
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
	token, ok := os.LookupEnv("GITHUB_TOKEN")
	if *repository == "" || *dependenciesPath == "" || flags.NArg() == 0 || !ok {
		return errors.New("Run the program as: signed-go-build release -github OWNER/REPO -dependencies FILE [-asset FILE] CLONE... with GITHUB_TOKEN set.")
	}
	dependencies, err := os.ReadFile(*dependenciesPath)
	if err != nil {
		return err
	}
	return githubrelease.Client{Token: token, HTTPClient: httpClient}.CreateRelease(githubrelease.Release{Repository: *repository, Clones: flags.Args(), Dependencies: string(dependencies), Assets: assets})
}
