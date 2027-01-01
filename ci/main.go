// Command ci holds the two commands that an operator runs for the CI stacks of the repositories in stacks.toml:
// set-github-app sets up the GitHub App that publishes the releases, and deploy-stacks creates
// or updates each repository's stack of infrastructure.yaml.
package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	_ "embed"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	tomltojson "TOML-to-JSON"
	"signed-go-build/aws"
	"signed-go-build/githubrelease"

	"github.com/tink-crypto/tink-go/v2/kwp/subtle"
)

//go:embed infrastructure.yaml
var template string

//go:embed stacks.toml
var stacksFile []byte

type stacksConfiguration struct {
	FedoraRelease      string            `json:"fedora_release"`
	GitHubRepositories map[string]string `json:"github_repositories"`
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

// A release takes the first permission, and a commit's status the second.
var appPermissions = []string{"contents", "statuses"}

// storeApp imports the GitHub App's private key into KMS, unless the key's alias names that key already, and records
// the App's client ID. It then takes a token for each GitHub repository, which shows that GitHub accepts the key.
func storeApp(client aws.Client, githubRepositories []string, clientID string, privateKeyFile []byte) (failure error) {
	block, _ := pem.Decode(privateKeyFile)
	if block == nil {
		return errors.New("The private key's file must hold the PEM block that GitHub generated.")
	}
	privateKey, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		return err
	}
	kms := func(action string, request map[string]any, reply any) error {
		return client.Call("kms", "TrentService."+action, request, reply)
	}
	var heldKey *string
	for request := (map[string]any{}); heldKey == nil; {
		var page struct {
			Aliases    []struct{ AliasName, TargetKeyId string }
			Truncated  bool
			NextMarker string
		}
		if err := kms("ListAliases", request, &page); err != nil {
			return err
		}
		for _, alias := range page.Aliases {
			if alias.AliasName == githubrelease.AppKeyAlias {
				heldKey = &alias.TargetKeyId
			}
		}
		if !page.Truncated {
			break
		}
		request["Marker"] = page.NextMarker
	}
	imported := false
	if heldKey != nil {
		var held struct{ PublicKey []byte }
		if err := kms("GetPublicKey", map[string]any{"KeyId": *heldKey}, &held); err != nil {
			return err
		}
		public, err := x509.ParsePKIXPublicKey(held.PublicKey)
		if err != nil {
			return err
		}
		imported = privateKey.PublicKey.Equal(public)
	}
	if imported {
		log.Printf("KMS already holds this private key as %s.", githubrelease.AppKeyAlias)
	} else {
		var created struct{ KeyMetadata struct{ KeyId string } }
		if err := kms("CreateKey", map[string]any{"KeySpec": fmt.Sprintf("RSA_%d", privateKey.N.BitLen()), "KeyUsage": "SIGN_VERIFY", "Origin": "EXTERNAL", "Description": "This key signs the GitHub App's requests for tokens."}, &created); err != nil {
			return err
		}
		// The alias names the new key last, so until then a failure leaves the key without a use.
		unusedKey := &created.KeyMetadata.KeyId
		defer func() {
			if unusedKey != nil {
				failure = errors.Join(failure, kms("ScheduleKeyDeletion", map[string]any{"KeyId": *unusedKey, "PendingWindowInDays": 7}, nil))
			}
		}()
		var parameters struct{ ImportToken, PublicKey []byte }
		if err := kms("GetParametersForImport", map[string]any{"KeyId": *unusedKey, "WrappingAlgorithm": "RSA_AES_KEY_WRAP_SHA_256", "WrappingKeySpec": "RSA_4096"}, &parameters); err != nil {
			return err
		}
		public, err := x509.ParsePKIXPublicKey(parameters.PublicKey)
		if err != nil {
			return err
		}
		wrappingKey, ok := public.(*rsa.PublicKey)
		if !ok {
			return fmt.Errorf("KMS answered a wrapping key of the type %T.", public)
		}
		content, err := x509.MarshalPKCS8PrivateKey(privateKey)
		if err != nil {
			return err
		}
		aesKey := make([]byte, 32)
		rand.Read(aesKey)
		wrapper, err := subtle.NewKWP(aesKey)
		if err != nil {
			return err
		}
		wrappedContent, err := wrapper.Wrap(content)
		if err != nil {
			return err
		}
		// KMS takes the AES key under its wrapping key, and then the private key under the AES key.
		// https://docs.aws.amazon.com/kms/latest/developerguide/importing-keys-encrypt-key-material.html
		wrappedAESKey, err := rsa.EncryptOAEP(sha256.New(), rand.Reader, wrappingKey, aesKey, nil)
		if err != nil {
			return err
		}
		if err := kms("ImportKeyMaterial", map[string]any{"KeyId": *unusedKey, "ImportToken": parameters.ImportToken, "EncryptedKeyMaterial": append(wrappedAESKey, wrappedContent...), "ExpirationModel": "KEY_MATERIAL_DOES_NOT_EXPIRE"}, nil); err != nil {
			return err
		}
		action := "CreateAlias"
		if heldKey != nil {
			action = "UpdateAlias"
		}
		if err := kms(action, map[string]any{"AliasName": githubrelease.AppKeyAlias, "TargetKeyId": *unusedKey}, nil); err != nil {
			return err
		}
		// The deferred call schedules the deletion of the key that the alias named before, if any.
		unusedKey = heldKey
		log.Printf("KMS now holds the private key as %s.", githubrelease.AppKeyAlias)
	}
	var held struct{ Parameters []struct{ Value string } }
	if err := client.Call("ssm", "AmazonSSM.GetParameters", map[string]any{"Names": []string{githubrelease.AppClientIDParameter}}, &held); err != nil {
		return err
	}
	if len(held.Parameters) == 0 || held.Parameters[0].Value != clientID {
		if err := client.Call("ssm", "AmazonSSM.PutParameter", map[string]any{"Name": githubrelease.AppClientIDParameter, "Value": clientID, "Type": "String", "Overwrite": true}, nil); err != nil {
			return err
		}
		log.Printf("Parameter Store now holds the client ID as %s.", githubrelease.AppClientIDParameter)
	}
	for _, repository := range githubRepositories {
		_, ok, err := githubrelease.RepositoryToken(client, repository, appPermissions...)
		if err != nil {
			return fmt.Errorf("The key and the client ID are stored, and the request for a token for %s failed. AWS can take minutes to show a new alias everywhere, so run the command again: %w", repository, err)
		}
		if !ok {
			log.Printf("The GitHub App is not installed on %s, so its builds publish no release.", repository)
		}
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
func stackAfterOperation(client *aws.Client, name string, pauseAndExportCredentials func() (aws.Credentials, error)) (stack, error) {
	for {
		stacks, err := describeStacks(*client, "StackName", name)
		if err != nil {
			return stack{}, err
		}
		if len(stacks) != 1 {
			return stack{}, fmt.Errorf("CloudFormation answered %d stacks for the name %s.", len(stacks), name)
		}
		if !strings.HasSuffix(stacks[0].StackStatus, "_IN_PROGRESS") {
			return stacks[0], nil
		}
		// A deployment of every stack can outlast one sign-in's session token.
		if client.Credentials, err = pauseAndExportCredentials(); err != nil {
			return stack{}, err
		}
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
func deployStacks(client aws.Client, held stacksConfiguration, pauseAndExportCredentials func() (aws.Credentials, error)) error {
	repositories := slices.Sorted(maps.Keys(held.GitHubRepositories))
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
		dailyStart := time.Date(2027, time.January, 1, 22, 0, 0, 0, time.UTC).Add(time.Duration(len(deployedStacks)) * 20 * time.Minute)
		deployedStacks[repository] = true
		parameters := [][2]string{
			{"Repository", repository},
			{"GitHubRepository", held.GitHubRepositories[repository]},
			{"SignedGoBuildRepository", signedGoBuildRepository},
			{"GoCIChecksRepository", goCIChecksRepository},
			{"ModuleRepositories", strings.Join(modules[repository], ",")},
			{"DailySchedule", fmt.Sprintf("cron(%d %d * * ? *)", dailyStart.Minute(), dailyStart.Hour())},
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
			deployed, err := stackAfterOperation(&client, name, pauseAndExportCredentials)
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
		deployed, err := stackAfterOperation(&client, name, pauseAndExportCredentials)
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

func setGitHubApp(client aws.Client, githubRepositories []string, operatorAnswers io.Reader) error {
	owners := map[string]bool{}
	for _, repository := range githubRepositories {
		owners[path.Dir(repository)] = true
	}
	// GitHub installs a private App only on the account that owns it.
	if len(owners) != 1 {
		return fmt.Errorf("The GitHub repositories of stacks.toml must have one owner, and they have %d.", len(owners))
	}
	owner := slices.Collect(maps.Keys(owners))[0]
	parameters := url.Values{"name": {owner + "-signed-go-build"}, "url": {"https://github.com/" + owner}, "public": {"false"}, "webhook_active": {"false"}}
	for _, permission := range appPermissions {
		parameters.Set(permission, "write")
	}
	log.Printf(`1. Open this address while you are signed in to GitHub as %s, and create the GitHub App:
   https://github.com/settings/apps/new?%s
2. On the App's page, generate a private key, which your browser downloads.
3. Install the App on the repositories that take releases.`, owner, parameters.Encode())
	answers := bufio.NewScanner(operatorAnswers)
	ask := func(question string) (string, error) {
		fmt.Fprint(log.Writer(), question+": ")
		answers.Scan()
		answer := strings.TrimSpace(answers.Text())
		if answer == "" {
			return "", errors.Join(errors.New("The command needs an answer to each question."), answers.Err())
		}
		return answer, nil
	}
	clientID, err := ask("Enter the client ID on the App's page")
	if err != nil {
		return err
	}
	privateKeyPath, err := ask("Enter the absolute path of the downloaded private key")
	if err != nil {
		return err
	}
	privateKeyFile, err := os.ReadFile(privateKeyPath)
	if err != nil {
		return err
	}
	return storeApp(client, githubRepositories, clientID, privateKeyFile)
}

// exportCredentials returns the credentials of the machine's AWS CLI, which renews a session token that is about to expire.
func exportCredentials() (aws.Credentials, error) {
	exported, err := exec.Command("aws", "configure", "export-credentials", "--format", "process").Output()
	if err != nil {
		return aws.Credentials{}, fmt.Errorf("The AWS CLI must be signed in, because the program takes its credentials from it: %w", err)
	}
	var credentials struct {
		AccessKeyID     string `json:"AccessKeyId"`
		SecretAccessKey string
		SessionToken    *string
	}
	err = json.Unmarshal(exported, &credentials)
	return aws.Credentials{AccessKeyID: credentials.AccessKeyID, SecretAccessKey: credentials.SecretAccessKey, SessionToken: credentials.SessionToken}, err
}

func run(arguments []string) error {
	if len(arguments) != 1 || (arguments[0] != "set-github-app" && arguments[0] != "deploy-stacks") {
		return errors.New("Run the program as: go -C ci run . set-github-app|deploy-stacks")
	}
	held, err := readStacksConfiguration(stacksFile)
	if err != nil {
		return err
	}
	region, err := exec.Command("aws", "configure", "get", "region").Output()
	if err != nil {
		return fmt.Errorf("The AWS CLI's configuration must name a region, because the program works in that region: %w", err)
	}
	credentials, err := exportCredentials()
	if err != nil {
		return err
	}
	client := aws.Client{Region: strings.TrimSpace(string(region)), Credentials: credentials, HTTPClient: http.DefaultClient}
	if arguments[0] == "deploy-stacks" {
		return deployStacks(client, held, func() (aws.Credentials, error) {
			time.Sleep(5 * time.Second)
			return exportCredentials()
		})
	}
	return setGitHubApp(client, slices.Sorted(maps.Values(held.GitHubRepositories)), os.Stdin)
}

func main() {
	log.SetFlags(0)
	if err := run(os.Args[1:]); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}
