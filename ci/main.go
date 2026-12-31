// Command ci holds the two commands that an operator runs for the CI stacks of the repositories in stacks.toml:
// set-github-tokens stores the GitHub token of each repository that the operator chooses, and deploy-stacks creates
// or updates each repository's stack of infrastructure.yaml.
package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	pbkdf2passwords "PBKDF2-passwords"
	tomltojson "TOML-to-JSON"
	"signed-go-build/aws"
)

//go:embed infrastructure.yaml
var template string

//go:embed stacks.toml
var stacksFile []byte

type stacksConfiguration struct {
	FedoraRelease      string            `json:"fedora_release"`
	GitHubRepositories map[string]string `json:"github_repositories"`
}

// The names are sorted, because the order of a map changes from run to run.
func (held stacksConfiguration) repositories() []string {
	return slices.Sorted(maps.Keys(held.GitHubRepositories))
}

// A CodeCommit repository's name becomes part of a parameter's name and
// of a stack's, and the release part of an AMI filter, so each is held to the characters of a name.
func readStacksConfiguration(content []byte) (stacksConfiguration, error) {
	converted, err := tomltojson.Convert(content)
	if err != nil {
		return stacksConfiguration{}, fmt.Errorf("stacks.toml must hold the TOML that TOML-to-JSON converts: %w", err)
	}
	var held stacksConfiguration
	decoder := json.NewDecoder(bytes.NewReader(converted))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&held); err != nil {
		return stacksConfiguration{}, fmt.Errorf("stacks.toml must hold fedora_release and github_repositories alone: %w", err)
	}
	if !regexp.MustCompile(`^[0-9]+$`).MatchString(held.FedoraRelease) {
		return stacksConfiguration{}, fmt.Errorf("The fedora_release of stacks.toml must be a number, and it is %q.", held.FedoraRelease)
	}
	for repository, github := range held.GitHubRepositories {
		if !regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`).MatchString(repository) || !regexp.MustCompile(`^[^/\s]+/[^/\s]+$`).MatchString(github) {
			return stacksConfiguration{}, fmt.Errorf("stacks.toml must name a CodeCommit repository and its GitHub repository as OWNER/REPO, and it holds %q and %q.", repository, github)
		}
	}
	return held, nil
}

// The instances clone these two CodeCommit repositories themselves, so the stack's library modules are the other
// modules that libraryModules finds.
const (
	signedGoBuildRepository = "signed-go-build"
	goCIChecksRepository    = "Go-CI-checks"
)

// Fedora's account owns the AMIs of Fedora Cloud.
const fedoraAccount = "125523088429"

const cloudFormationVersion = "2010-05-15"

func tokenParameter(repository string) string {
	return "/signed-go-build/" + repository + "/github-token"
}

// storeTokens asks about each repository in turn. For each one that the operator chooses, it reads a GitHub token
// and stores it as a SecureString, which it leaves alone while Parameter Store holds the same token.
func storeTokens(client aws.Client, repositories []string, chooses func(repository string) (bool, error), readToken func(repository string) (string, error)) error {
	for _, repository := range repositories {
		chosen, err := chooses(repository)
		if err != nil {
			return err
		}
		if !chosen {
			continue
		}
		token, err := readToken(repository)
		if err != nil {
			return err
		}
		if token == "" {
			return fmt.Errorf("The token of %s must hold at least one character.", repository)
		}
		var held struct{ Parameters []struct{ Value string } }
		if err := client.Call("ssm", "AmazonSSM.GetParameters", map[string]any{"Names": []string{tokenParameter(repository)}, "WithDecryption": true}, &held); err != nil {
			return err
		}
		if len(held.Parameters) == 1 && held.Parameters[0].Value == token {
			log.Printf("Parameter Store already holds this token as %s, so it stays as it is.", tokenParameter(repository))
			continue
		}
		if err := client.Call("ssm", "AmazonSSM.PutParameter", map[string]any{"Name": tokenParameter(repository), "Value": token, "Type": "SecureString", "Overwrite": true}, &struct{}{}); err != nil {
			return err
		}
		log.Printf("Parameter Store now holds the token as %s.", tokenParameter(repository))
	}
	return nil
}

type stack struct {
	StackName, StackStatus, StackStatusReason string
	Parameters                                []struct{ ParameterKey, ParameterValue string } `xml:"Parameters>member"`
}

// describeStacks returns the stacks that the selection names, or every stack of the region for an empty one, from
// each page of CloudFormation's answer.
func describeStacks(client aws.Client, selection ...string) ([]stack, error) {
	var stacks []stack
	for parameters := selection; ; {
		var page struct {
			Stacks    []stack `xml:"DescribeStacksResult>Stacks>member"`
			NextToken *string `xml:"DescribeStacksResult>NextToken"`
		}
		if err := client.CallQuery("cloudformation", cloudFormationVersion, "DescribeStacks", &page, parameters...); err != nil {
			return nil, err
		}
		stacks = append(stacks, page.Stacks...)
		if page.NextToken == nil {
			return stacks, nil
		}
		parameters = append(slices.Clone(selection), "NextToken", *page.NextToken)
	}
}

// stackAfterOperation returns the stack once CloudFormation has ended its operation on it.
func stackAfterOperation(client aws.Client, name string, pause func()) (stack, error) {
	for {
		stacks, err := describeStacks(client, "StackName", name)
		if err != nil {
			return stack{}, err
		}
		if len(stacks) != 1 {
			return stack{}, fmt.Errorf("CloudFormation answered %d stacks for the name %s.", len(stacks), name)
		}
		if !strings.HasSuffix(stacks[0].StackStatus, "_IN_PROGRESS") {
			return stacks[0], nil
		}
		pause()
	}
}

// libraryModules returns the CodeCommit repositories of the modules that a go.mod replaces with ../MODULE, and of those
// that it requires as the GitHub repository that githubRepositories gives a CodeCommit repository.
func libraryModules(goMod []byte, githubRepositories map[string]string) []string {
	modules := []string{}
	add := func(module string) {
		if module != signedGoBuildRepository && module != goCIChecksRepository && !slices.Contains(modules, module) {
			modules = append(modules, module)
		}
	}
	for _, replaced := range regexp.MustCompile(`(?m)^\s*(?:replace\s+)?\S+\s+=>\s+\.\./([^/\s]+)\s*$`).FindAllSubmatch(goMod, -1) {
		add(string(replaced[1]))
	}
	for _, required := range regexp.MustCompile(`(?m)^(?:require)?[ \t]+github\.com/(\S+) v\S+`).FindAllSubmatch(goMod, -1) {
		for _, repository := range slices.Sorted(maps.Keys(githubRepositories)) {
			if githubRepositories[repository] == string(required[1]) {
				add(repository)
			}
		}
	}
	return modules
}

// deployStacks creates the CI stack of each repository, or updates it when its template or one of the parameters
// that the command passes differs. docs/ci.md states the order of the stacks.
func deployStacks(client aws.Client, held stacksConfiguration, pause func()) error {
	repositories := held.repositories()
	modules := map[string][]string{}
	for _, repository := range repositories {
		var goMod struct {
			Content []byte `json:"fileContent"`
		}
		if err := client.Call("codecommit", "CodeCommit_20150413.GetFile", map[string]string{"repositoryName": repository, "filePath": "go.mod", "commitSpecifier": "main"}, &goMod); err != nil {
			return err
		}
		modules[repository] = libraryModules(goMod.Content, held.GitHubRepositories)
		for _, module := range modules[repository] {
			if _, ok := held.GitHubRepositories[module]; !ok {
				return fmt.Errorf("stacks.toml must name %s, because the go.mod of %s replaces it and the instances of %s wait for its signed build.", module, repository, repository)
			}
		}
	}
	var vpcs struct {
		IDs []string `xml:"vpcSet>item>vpcId"`
	}
	if err := client.CallEC2("DescribeVpcs", &vpcs, "Filter.1.Name", "is-default", "Filter.1.Value.1", "true"); err != nil {
		return err
	}
	if len(vpcs.IDs) != 1 {
		return errors.New("The region must have a default VPC, in which the launch templates start the instances.")
	}
	type image struct {
		ID           string `xml:"imageId"`
		CreationDate string `xml:"creationDate"`
	}
	var images struct {
		Images []image `xml:"imagesSet>item"`
	}
	if err := client.CallEC2("DescribeImages", &images, "Owner.1", fedoraAccount, "Filter.1.Name", "name", "Filter.1.Value.1", "Fedora-Cloud-Base-AmazonEC2.aarch64-"+held.FedoraRelease+"-*"); err != nil {
		return err
	}
	if len(images.Images) == 0 {
		return fmt.Errorf("Fedora's account must offer an arm64 AMI of Fedora Cloud %s in the region.", held.FedoraRelease)
	}
	stacks, err := describeStacks(client)
	if err != nil {
		return err
	}
	for deployedStacks := map[string]bool{}; len(deployedStacks) < len(repositories); {
		next := slices.IndexFunc(repositories, func(repository string) bool {
			return !deployedStacks[repository] && !slices.ContainsFunc(modules[repository], func(module string) bool { return !deployedStacks[module] })
		})
		if next < 0 {
			return errors.New("Each repository of stacks.toml must follow its library modules, and the go.mod files of the remaining ones replace each other in a circle.")
		}
		repository := repositories[next]
		deployedStacks[repository] = true
		parameters := [][2]string{
			{"Repository", repository},
			{"GitHubRepository", held.GitHubRepositories[repository]},
			{"GitHubTokenParameter", tokenParameter(repository)},
			{"SignedGoBuildRepository", signedGoBuildRepository},
			{"GoCIChecksRepository", goCIChecksRepository},
			{"ModuleRepositories", strings.Join(modules[repository], ",")},
			{"VpcId", vpcs.IDs[0]},
			// EC2 writes each creation date in one UTC form, so the dates sort as text.
			{"ImageId", slices.MaxFunc(images.Images, func(a, b image) int { return strings.Compare(a.CreationDate, b.CreationDate) }).ID},
		}
		name := "signed-go-build-" + repository
		request := []string{"StackName", name, "TemplateBody", template, "Capabilities.member.1", "CAPABILITY_IAM"}
		for i, parameter := range parameters {
			member := fmt.Sprintf("Parameters.member.%d.", i+1)
			request = append(request, member+"ParameterKey", parameter[0], member+"ParameterValue", parameter[1])
		}
		action, completed := "CreateStack", "CREATE_COMPLETE"
		if slices.ContainsFunc(stacks, func(s stack) bool { return s.StackName == name }) {
			action, completed = "UpdateStack", "UPDATE_COMPLETE"
			deployed, err := stackAfterOperation(client, name, pause)
			if err != nil {
				return err
			}
			var deployedTemplate struct {
				Body string `xml:"GetTemplateResult>TemplateBody"`
			}
			if err := client.CallQuery("cloudformation", cloudFormationVersion, "GetTemplate", &deployedTemplate, "StackName", name); err != nil {
				return err
			}
			deployedValues := map[string]string{}
			for _, parameter := range deployed.Parameters {
				deployedValues[parameter.ParameterKey] = parameter.ParameterValue
			}
			if deployedTemplate.Body == template && !slices.ContainsFunc(parameters, func(parameter [2]string) bool {
				value, ok := deployedValues[parameter[0]]
				return !ok || value != parameter[1]
			}) {
				log.Printf("The stack %s already has this template and these parameters, so it stays as it is.", name)
				continue
			}
		}
		log.Printf("%s starts for the stack %s.", action, name)
		if err := client.CallQuery("cloudformation", cloudFormationVersion, action, nil, request...); err != nil {
			return err
		}
		deployed, err := stackAfterOperation(client, name, pause)
		if err != nil {
			return err
		}
		if deployed.StackStatus != completed {
			return fmt.Errorf("The stack %s ended in the status %s: %s CloudFormation's events of the stack name the resource that failed.", name, deployed.StackStatus, deployed.StackStatusReason)
		}
		log.Printf("The stack %s is now in the status %s.", name, completed)
	}
	return nil
}

func run(arguments []string) error {
	if len(arguments) != 1 || (arguments[0] != "set-github-tokens" && arguments[0] != "deploy-stacks") {
		return errors.New("Run the program as: go -C ci run . set-github-tokens, or as: go -C ci run . deploy-stacks")
	}
	held, err := readStacksConfiguration(stacksFile)
	if err != nil {
		return err
	}
	// The machine's AWS CLI holds the operator's sign-in. It prints the region of its configuration, and its
	// credentials as a credential process's JSON.
	region, err := exec.Command("aws", "configure", "get", "region").Output()
	if err != nil {
		return fmt.Errorf("The AWS CLI's configuration must name a region, because the program works in that region: %w", err)
	}
	exported, err := exec.Command("aws", "configure", "export-credentials", "--format", "process").Output()
	if err != nil {
		return fmt.Errorf("The AWS CLI must be signed in, because the program takes its credentials from it: %w", err)
	}
	var credentials struct {
		AccessKeyID     string `json:"AccessKeyId"`
		SecretAccessKey string
		SessionToken    *string
	}
	if err := json.Unmarshal(exported, &credentials); err != nil {
		return err
	}
	client := aws.Client{Region: strings.TrimSpace(string(region)), Credentials: aws.Credentials{AccessKeyID: credentials.AccessKeyID, SecretAccessKey: credentials.SecretAccessKey, SessionToken: credentials.SessionToken}, HTTPClient: http.DefaultClient}
	if arguments[0] == "deploy-stacks" {
		return deployStacks(client, held, func() { time.Sleep(5 * time.Second) })
	}
	return storeTokens(client, held.repositories(), func(repository string) (bool, error) {
		for {
			fmt.Fprintf(os.Stderr, "Store a GitHub token for %s? [y/n] ", repository)
			// The answer is read a byte at a time, which leaves what follows its line to the token's read.
			var answer []byte
			for character := make([]byte, 1); ; answer = append(answer, character[0]) {
				if _, err := os.Stdin.Read(character); err != nil {
					return false, fmt.Errorf("Standard input ended before an answer for %s: %w", repository, err)
				}
				if character[0] == '\n' {
					break
				}
			}
			switch strings.TrimSpace(string(answer)) {
			case "y":
				return true, nil
			case "n":
				return false, nil
			}
		}
	}, func(repository string) (string, error) {
		// The signals end the read of a token alone, so Ctrl-C at a question ends the program as usual.
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
		defer stop()
		token, err := pbkdf2passwords.ReadSecret(ctx, os.Stdin, "GitHub token of "+repository+": ")
		switch {
		case err == context.Canceled:
			return "", fmt.Errorf("A signal ended the command before it read the token of %s.", repository)
		// An end of the input leaves what was typed as the token.
		case err == io.EOF:
			return token, nil
		}
		return token, err
	})
}

func main() {
	log.SetFlags(0)
	if err := run(os.Args[1:]); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}
