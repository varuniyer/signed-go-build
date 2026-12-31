// Command ci holds the two commands that an operator runs for a repository's CI stack: set-github-token stores the
// repository's GitHub token, and deploy-stack creates or updates the stack of infrastructure.yaml.
package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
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
	"signed-go-build/aws"
)

//go:embed infrastructure.yaml
var template string

const usage = "Run the program as: go -C ci run . set-github-token -region R REPOSITORY, or as: go -C ci run . deploy-stack -region R -github OWNER/REPO -fedora RELEASE REPOSITORY"

// The instances clone these two CodeCommit repositories themselves, so the stack's library modules are the other
// directories that the repository's go.mod replaces.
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

// storeToken stores the repository's GitHub token as a SecureString, and reports whether it wrote the parameter,
// which it leaves alone while Parameter Store holds the same token.
func storeToken(client aws.Client, repository, token string) (bool, error) {
	var held struct{ Parameters []struct{ Value string } }
	if err := client.Call("ssm", "AmazonSSM.GetParameters", map[string]any{"Names": []string{tokenParameter(repository)}, "WithDecryption": true}, &held); err != nil {
		return false, err
	}
	if len(held.Parameters) == 1 && held.Parameters[0].Value == token {
		return false, nil
	}
	return true, client.Call("ssm", "AmazonSSM.PutParameter", map[string]any{"Name": tokenParameter(repository), "Value": token, "Type": "SecureString", "Overwrite": true}, &struct{}{})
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

// deployStack creates the repository's CI stack, or updates it when its template or one of the parameters that it
// passes differs, and returns a sentence on what it did.
func deployStack(client aws.Client, repository, github, fedora string, pause func()) (string, error) {
	var goMod struct {
		Content []byte `json:"fileContent"`
	}
	if err := client.Call("codecommit", "CodeCommit_20150413.GetFile", map[string]string{"repositoryName": repository, "filePath": "go.mod", "commitSpecifier": "main"}, &goMod); err != nil {
		return "", err
	}
	modules := []string{}
	for _, replaced := range regexp.MustCompile(`(?m)^\s*(?:replace\s+)?\S+\s+=>\s+\.\./([^/\s]+)\s*$`).FindAllSubmatch(goMod.Content, -1) {
		if module := string(replaced[1]); module != signedGoBuildRepository && module != goCIChecksRepository {
			modules = append(modules, module)
		}
	}
	var vpcs struct {
		IDs []string `xml:"vpcSet>item>vpcId"`
	}
	if err := client.CallEC2("DescribeVpcs", &vpcs, "Filter.1.Name", "is-default", "Filter.1.Value.1", "true"); err != nil {
		return "", err
	}
	if len(vpcs.IDs) != 1 {
		return "", errors.New("The region must have a default VPC, in which the launch templates start the instances.")
	}
	type image struct {
		ID           string `xml:"imageId"`
		CreationDate string `xml:"creationDate"`
	}
	var images struct {
		Images []image `xml:"imagesSet>item"`
	}
	if err := client.CallEC2("DescribeImages", &images, "Owner.1", fedoraAccount, "Filter.1.Name", "name", "Filter.1.Value.1", "Fedora-Cloud-Base-AmazonEC2.aarch64-"+fedora+"-*"); err != nil {
		return "", err
	}
	if len(images.Images) == 0 {
		return "", fmt.Errorf("Fedora's account must offer an arm64 AMI of Fedora Cloud %s in the region.", fedora)
	}
	parameters := [][2]string{
		{"Repository", repository},
		{"GitHubRepository", github},
		{"GitHubTokenParameter", tokenParameter(repository)},
		{"SignedGoBuildRepository", signedGoBuildRepository},
		{"GoCIChecksRepository", goCIChecksRepository},
		{"ModuleRepositories", strings.Join(modules, ",")},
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
	stacks, err := describeStacks(client)
	if err != nil {
		return "", err
	}
	action, completed := "CreateStack", "CREATE_COMPLETE"
	if slices.ContainsFunc(stacks, func(s stack) bool { return s.StackName == name }) {
		action, completed = "UpdateStack", "UPDATE_COMPLETE"
		deployed, err := stackAfterOperation(client, name, pause)
		if err != nil {
			return "", err
		}
		var held struct {
			Template string `xml:"GetTemplateResult>TemplateBody"`
		}
		if err := client.CallQuery("cloudformation", cloudFormationVersion, "GetTemplate", &held, "StackName", name); err != nil {
			return "", err
		}
		deployedValues := map[string]string{}
		for _, parameter := range deployed.Parameters {
			deployedValues[parameter.ParameterKey] = parameter.ParameterValue
		}
		if held.Template == template && !slices.ContainsFunc(parameters, func(parameter [2]string) bool {
			value, ok := deployedValues[parameter[0]]
			return !ok || value != parameter[1]
		}) {
			return fmt.Sprintf("The stack %s already has this template and these parameters, so it stays as it is.", name), nil
		}
	}
	if err := client.CallQuery("cloudformation", cloudFormationVersion, action, nil, request...); err != nil {
		return "", err
	}
	deployed, err := stackAfterOperation(client, name, pause)
	if err != nil {
		return "", err
	}
	if deployed.StackStatus != completed {
		return "", fmt.Errorf("The stack %s ended in the status %s: %s CloudFormation's events of the stack name the resource that failed.", name, deployed.StackStatus, deployed.StackStatusReason)
	}
	return fmt.Sprintf("%s ended for the stack %s, which is now in the status %s.", action, name, completed), nil
}

func run(arguments []string) error {
	if len(arguments) == 0 || (arguments[0] != "set-github-token" && arguments[0] != "deploy-stack") {
		return errors.New(usage)
	}
	deploys := arguments[0] == "deploy-stack"
	flags := flag.NewFlagSet(arguments[0], flag.ContinueOnError)
	region := flags.String("region", "", "Name the AWS region.")
	var github, fedora string
	if deploys {
		flags.StringVar(&github, "github", "", "Name the GitHub repository as OWNER/REPO.")
		flags.StringVar(&fedora, "fedora", "", "Give the Fedora release of the instances' AMI, such as 45.")
	}
	if err := flags.Parse(arguments[1:]); err != nil {
		return err
	}
	repository := flags.Arg(0)
	// The repository's name becomes part of a parameter's name and of the stack's, and the release part of a filter.
	if *region == "" || flags.NArg() != 1 || !regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`).MatchString(repository) ||
		(deploys && (github == "" || !regexp.MustCompile(`^[0-9]+$`).MatchString(fedora))) {
		return errors.New(usage)
	}
	// The machine's AWS CLI holds the operator's sign-in, and prints its credentials as a credential process's JSON.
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
	client := aws.Client{Region: *region, Credentials: aws.Credentials{AccessKeyID: credentials.AccessKeyID, SecretAccessKey: credentials.SecretAccessKey, SessionToken: credentials.SessionToken}, HTTPClient: http.DefaultClient}
	if deploys {
		result, err := deployStack(client, repository, github, fedora, func() { time.Sleep(5 * time.Second) })
		if err != nil {
			return err
		}
		log.Print(result)
		return nil
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	token, err := pbkdf2passwords.ReadSecret(ctx, os.Stdin, "GitHub token of "+repository+": ")
	switch {
	case err == context.Canceled:
		return errors.New("A signal ended the command before it read a token.")
	// An end of the input leaves what was typed as the token.
	case err != nil && err != io.EOF:
		return err
	}
	if token == "" {
		return errors.New("The token must hold at least one character.")
	}
	written, err := storeToken(client, repository, token)
	if err != nil {
		return err
	}
	if written {
		log.Printf("Parameter Store now holds the token as %s.", tokenParameter(repository))
	} else {
		log.Printf("Parameter Store already holds this token as %s, so it stays as it is.", tokenParameter(repository))
	}
	return nil
}

func main() {
	log.SetFlags(0)
	if err := run(os.Args[1:]); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}
