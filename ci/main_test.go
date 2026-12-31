package main

import (
	"bytes"
	"encoding/xml"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"testing"

	"signed-go-build/aws"
	"signed-go-build/aws/awsfake"
)

type fakeImage struct{ owner, name, id, creationDate string }

type fakeStack struct {
	name, template string
	parameters     map[string]string
	capabilities   []string
	// DescribeStacks answers the statuses in turn, and the last of them from then on.
	statuses []string
}

// A fakeRegion answers CloudFormation and EC2, and its account every other service. DescribeStacks answers one
// stack a page, so a caller finds a stack only when it reads every page.
type fakeRegion struct {
	*awsfake.Account
	defaultVPCs []string
	images      []fakeImage
	stacks      []*fakeStack
	// A CreateStack or an UpdateStack gives its stack these statuses.
	operationStatuses []string
	writes            []string
}

func (f *fakeRegion) RoundTrip(request *http.Request) (*http.Response, error) {
	if target := request.Header.Get("x-amz-target"); target != "" {
		if target == "AmazonSSM.PutParameter" {
			f.writes = append(f.writes, target)
		}
		return f.Account.RoundTrip(request)
	}
	body, err := io.ReadAll(request.Body)
	if err != nil {
		return nil, err
	}
	form, err := url.ParseQuery(string(body))
	if err != nil {
		return nil, err
	}
	answer := func(status int, content any) (*http.Response, error) {
		encoded, err := xml.Marshal(content)
		return &http.Response{StatusCode: status, Status: http.StatusText(status), Body: io.NopCloser(bytes.NewReader(encoded))}, err
	}
	type member struct{ ParameterKey, ParameterValue string }
	type describedStack struct {
		StackName, StackStatus string
		Parameters             []member `xml:"Parameters>member"`
	}
	named := slices.IndexFunc(f.stacks, func(s *fakeStack) bool { return s.name == form.Get("StackName") })
	missing := struct {
		XMLName xml.Name `xml:"ErrorResponse"`
		Message string   `xml:"Error>Message"`
	}{Message: "Stack with id " + form.Get("StackName") + " does not exist"}
	switch form.Get("Action") {
	case "DescribeVpcs":
		reply := struct {
			XMLName xml.Name `xml:"DescribeVpcsResponse"`
			IDs     []string `xml:"vpcSet>item>vpcId"`
		}{}
		if form.Get("Filter.1.Name") == "is-default" && form.Get("Filter.1.Value.1") == "true" {
			reply.IDs = f.defaultVPCs
		}
		return answer(http.StatusOK, reply)
	case "DescribeImages":
		type item struct {
			ImageID      string `xml:"imageId"`
			CreationDate string `xml:"creationDate"`
		}
		reply := struct {
			XMLName xml.Name `xml:"DescribeImagesResponse"`
			Images  []item   `xml:"imagesSet>item"`
		}{}
		for _, image := range f.images {
			if matched, err := path.Match(form.Get("Filter.1.Value.1"), image.name); err != nil {
				return nil, err
			} else if matched && form.Get("Filter.1.Name") == "name" && image.owner == form.Get("Owner.1") {
				reply.Images = append(reply.Images, item{image.id, image.creationDate})
			}
		}
		return answer(http.StatusOK, reply)
	case "DescribeStacks":
		reply := struct {
			XMLName   xml.Name         `xml:"DescribeStacksResponse"`
			Stacks    []describedStack `xml:"DescribeStacksResult>Stacks>member"`
			NextToken *string          `xml:"DescribeStacksResult>NextToken"`
		}{}
		page := named
		if !form.Has("StackName") {
			page, _ = strconv.Atoi(form.Get("NextToken"))
			if page+1 < len(f.stacks) {
				next := strconv.Itoa(page + 1)
				reply.NextToken = &next
			}
		} else if named < 0 {
			return answer(http.StatusBadRequest, missing)
		}
		if page < len(f.stacks) {
			held := f.stacks[page]
			described := describedStack{StackName: held.name, StackStatus: held.statuses[0]}
			if len(held.statuses) > 1 {
				held.statuses = held.statuses[1:]
			}
			for _, key := range slices.Sorted(maps.Keys(held.parameters)) {
				described.Parameters = append(described.Parameters, member{key, held.parameters[key]})
			}
			reply.Stacks = []describedStack{described}
		}
		return answer(http.StatusOK, reply)
	case "GetTemplate":
		if named < 0 {
			return answer(http.StatusBadRequest, missing)
		}
		return answer(http.StatusOK, struct {
			XMLName  xml.Name `xml:"GetTemplateResponse"`
			Template string   `xml:"GetTemplateResult>TemplateBody"`
		}{Template: f.stacks[named].template})
	case "CreateStack", "UpdateStack":
		f.writes = append(f.writes, form.Get("Action")+" "+form.Get("StackName"))
		if (form.Get("Action") == "CreateStack") != (named < 0) {
			return answer(http.StatusBadRequest, missing)
		}
		if named < 0 {
			f.stacks = append(f.stacks, &fakeStack{name: form.Get("StackName")})
			named = len(f.stacks) - 1
		}
		written := f.stacks[named]
		written.template, written.parameters, written.capabilities = form.Get("TemplateBody"), map[string]string{}, form["Capabilities.member.1"]
		for i := 1; form.Has("Parameters.member." + strconv.Itoa(i) + ".ParameterKey"); i++ {
			written.parameters[form.Get("Parameters.member."+strconv.Itoa(i)+".ParameterKey")] = form.Get("Parameters.member." + strconv.Itoa(i) + ".ParameterValue")
		}
		written.statuses = slices.Clone(f.operationStatuses)
		return answer(http.StatusOK, struct {
			XMLName xml.Name `xml:"Response"`
		}{})
	}
	return answer(http.StatusBadRequest, struct {
		XMLName xml.Name `xml:"ErrorResponse"`
	}{})
}

func goMod(modules ...string) []byte {
	content := "module tested\n\ngo 1.27\n\nreplace (\n\tGo-CI-checks => ../Go-CI-checks\n\tsigned-go-build => ../signed-go-build\n)\n"
	for _, module := range modules {
		content += "\nreplace " + module + " => ../" + module + "\n"
	}
	return []byte(content)
}

func newFakeRegion() (*fakeRegion, aws.Client, stacksConfiguration) {
	region := &fakeRegion{
		Account: &awsfake.Account{Parameters: map[string]string{}, Files: map[string][]byte{
			"server/go.mod":         goMod("first-library", "second-library"),
			"first-library/go.mod":  goMod("second-library"),
			"second-library/go.mod": goMod(),
		}},
		defaultVPCs: []string{"vpc-default"},
		images: []fakeImage{
			{fedoraAccount, "Fedora-Cloud-Base-AmazonEC2.aarch64-45-20261229.0", "ami-newest-45", "2026-12-29T07:00:00.000Z"},
			{fedoraAccount, "Fedora-Cloud-Base-AmazonEC2.aarch64-45-20261201.0", "ami-older-45", "2026-12-01T07:00:00.000Z"},
			{fedoraAccount, "Fedora-Cloud-Base-AmazonEC2.aarch64-46-20261230.0", "ami-46", "2026-12-30T07:00:00.000Z"},
			{fedoraAccount, "Fedora-Cloud-Base-AmazonEC2.x86_64-45-20261230.0", "ami-x86-64", "2026-12-30T07:00:00.000Z"},
			{"another-account", "Fedora-Cloud-Base-AmazonEC2.aarch64-45-20261231.0", "ami-of-another-account", "2026-12-31T07:00:00.000Z"},
		},
		stacks: []*fakeStack{
			{name: "first-other-stack", statuses: []string{"CREATE_COMPLETE"}},
			{name: "second-other-stack", statuses: []string{"CREATE_COMPLETE"}},
		},
	}
	return region, aws.Client{Region: "us-east-2", Credentials: aws.Credentials{AccessKeyID: "id", SecretAccessKey: "secret"}, HTTPClient: &http.Client{Transport: region}},
		stacksConfiguration{FedoraRelease: "45", GitHubRepositories: map[string]string{"server": "owner/server", "first-library": "owner/first", "second-library": "owner/second"}}
}

func TestStoreTokensAsksAboutEachRepositoryAndWritesOnlyAChosenRepositorysOtherToken(t *testing.T) {
	region, client, _ := newFakeRegion()
	for _, step := range []struct {
		tokens  map[string]string
		held    map[string]string
		writes  int
		failure string
	}{
		{map[string]string{"first": "first-token", "third": "third-token"}, map[string]string{"/signed-go-build/first/github-token": "first-token", "/signed-go-build/third/github-token": "third-token"}, 2, ""},
		{map[string]string{"first": "first-token", "third": "third-token"}, map[string]string{"/signed-go-build/first/github-token": "first-token", "/signed-go-build/third/github-token": "third-token"}, 0, ""},
		{map[string]string{"second": "second-token", "third": "another-token"}, map[string]string{"/signed-go-build/first/github-token": "first-token", "/signed-go-build/second/github-token": "second-token", "/signed-go-build/third/github-token": "another-token"}, 2, ""},
		{map[string]string{"first": "newer-token", "second": ""}, map[string]string{"/signed-go-build/first/github-token": "newer-token", "/signed-go-build/second/github-token": "second-token", "/signed-go-build/third/github-token": "another-token"}, 1, "The token of second must hold at least one character."},
	} {
		var asked, read []string
		writes := len(region.writes)
		err := storeTokens(client, []string{"first", "second", "third"}, func(repository string) (bool, error) {
			asked = append(asked, repository)
			_, chosen := step.tokens[repository]
			return chosen, nil
		}, func(repository string) (string, error) {
			read = append(read, repository)
			return step.tokens[repository], nil
		})
		if (err == nil) != (step.failure == "") || (err != nil && err.Error() != step.failure) {
			t.Fatalf("storeTokens with %v returned %v, and the test expected the failure %q.", step.tokens, err, step.failure)
		}
		// A run that stops at a token asks about the repositories up to that one alone.
		expectedAsked := []string{"first", "second", "third"}
		if step.failure != "" {
			expectedAsked = []string{"first", "second"}
		}
		if !slices.Equal(asked, expectedAsked) || !slices.Equal(read, slices.Sorted(maps.Keys(step.tokens))) {
			t.Fatalf("storeTokens with %v asked about %v and read the tokens of %v.", step.tokens, asked, read)
		}
		if !maps.Equal(region.Parameters, step.held) || len(region.writes)-writes != step.writes {
			t.Fatalf("After storeTokens with %v and %d writes, Parameter Store holds %v, and the test expected %d writes and %v.", step.tokens, len(region.writes)-writes, region.Parameters, step.writes, step.held)
		}
	}
}

func TestDeployStacksCreatesEachStackAfterItsModulesAndUpdatesOnlyAStackThatDiffers(t *testing.T) {
	region, client, held := newFakeRegion()
	pauses := 0
	committed, err := os.ReadFile("infrastructure.yaml")
	if err != nil {
		t.Fatal(err)
	}
	image := "ami-newest-45"
	stackOf := func(repository string) *fakeStack {
		return region.stacks[slices.IndexFunc(region.stacks, func(s *fakeStack) bool { return s.name == "signed-go-build-"+repository })]
	}
	expect := func(step string, writes ...string) {
		t.Helper()
		sent := len(region.writes)
		if err := deployStacks(client, held, func() { pauses++ }); err != nil {
			t.Fatalf("%s returned %v.", step, err)
		}
		if !slices.Equal(region.writes[sent:], writes) {
			t.Fatalf("%s sent the writes %v, and the test expected %v.", step, region.writes[sent:], writes)
		}
		for repository, expected := range map[string][2]string{"server": {"owner/server", "first-library,second-library"}, "first-library": {"owner/first", "second-library"}, "second-library": {"owner/second", ""}} {
			parameters := map[string]string{
				"Repository": repository, "GitHubRepository": expected[0], "GitHubTokenParameter": "/signed-go-build/" + repository + "/github-token",
				"SignedGoBuildRepository": "signed-go-build", "GoCIChecksRepository": "Go-CI-checks",
				"ModuleRepositories": expected[1], "VpcId": "vpc-default", "ImageId": image,
			}
			if deployed := stackOf(repository); deployed.template != string(committed) || !maps.Equal(deployed.parameters, parameters) || !slices.Equal(deployed.capabilities, []string{"CAPABILITY_IAM"}) {
				t.Fatalf("After %s the stack %s has the parameters %v and the capabilities %v, with a template of %d bytes.", step, deployed.name, deployed.parameters, deployed.capabilities, len(deployed.template))
			}
		}
	}

	region.operationStatuses = []string{"CREATE_IN_PROGRESS", "CREATE_IN_PROGRESS", "CREATE_COMPLETE"}
	expect("The first deploy", "CreateStack signed-go-build-second-library", "CreateStack signed-go-build-first-library", "CreateStack signed-go-build-server")
	if pauses != 6 {
		t.Fatalf("The first deploy paused %d times for three stacks that were in progress at two answers each.", pauses)
	}
	expect("A deploy of unchanged stacks")

	region.images = append(region.images, fakeImage{fedoraAccount, "Fedora-Cloud-Base-AmazonEC2.aarch64-45-20261230.0", "ami-released-later", "2026-12-30T07:00:00.000Z"})
	image = "ami-released-later"
	region.operationStatuses = []string{"UPDATE_IN_PROGRESS", "UPDATE_COMPLETE_CLEANUP_IN_PROGRESS", "UPDATE_COMPLETE"}
	expect("A deploy after a newer AMI", "UpdateStack signed-go-build-second-library", "UpdateStack signed-go-build-first-library", "UpdateStack signed-go-build-server")

	stackOf("first-library").template = "An earlier template"
	expect("A deploy over another template of one stack", "UpdateStack signed-go-build-first-library")

	stackOf("first-library").parameters["GitHubRepository"] = "owner/another"
	region.operationStatuses = []string{"UPDATE_IN_PROGRESS", "UPDATE_ROLLBACK_COMPLETE"}
	sent := len(region.writes)
	if err := deployStacks(client, held, func() {}); err == nil || !strings.Contains(err.Error(), "UPDATE_ROLLBACK_COMPLETE") || !slices.Equal(region.writes[sent:], []string{"UpdateStack signed-go-build-first-library"}) {
		t.Fatalf("A deploy that CloudFormation rolled back returned %v after the writes %v.", err, region.writes[sent:])
	}
}

func TestDeployStacksStopsBeforeItsFirstWrite(t *testing.T) {
	for _, stop := range []struct {
		name    string
		change  func(*fakeRegion, *stacksConfiguration)
		failure string
	}{
		{"a release without an AMI", func(_ *fakeRegion, held *stacksConfiguration) { held.FedoraRelease = "44" }, "Fedora Cloud 44"},
		{"a region without a default VPC", func(region *fakeRegion, _ *stacksConfiguration) { region.defaultVPCs = nil }, "default VPC"},
		{"a module that stacks.toml leaves out", func(_ *fakeRegion, held *stacksConfiguration) { delete(held.GitHubRepositories, "second-library") }, "stacks.toml must name second-library"},
		{"modules that replace each other", func(region *fakeRegion, _ *stacksConfiguration) {
			region.Files["second-library/go.mod"] = goMod("first-library")
		}, "in a circle"},
	} {
		region, client, held := newFakeRegion()
		stop.change(region, &held)
		if err := deployStacks(client, held, func() {}); err == nil || !strings.Contains(err.Error(), stop.failure) || len(region.writes) != 0 {
			t.Fatalf("A deploy with %s returned %v after the writes %v.", stop.name, err, region.writes)
		}
	}
}

func TestReadStacksConfigurationTakesTheCommittedFileAndRefusesAnotherForm(t *testing.T) {
	committed, err := os.ReadFile("stacks.toml")
	if err != nil {
		t.Fatal(err)
	}
	if held, err := readStacksConfiguration(committed); err != nil || len(held.GitHubRepositories) == 0 {
		t.Fatalf("readStacksConfiguration returned %v and %v for the committed stacks.toml.", held, err)
	}
	held, err := readStacksConfiguration([]byte("fedora_release = \"45\"\n[github_repositories]\nserver = \"owner/server\"\n"))
	if err != nil || held.FedoraRelease != "45" || !maps.Equal(held.GitHubRepositories, map[string]string{"server": "owner/server"}) {
		t.Fatalf("readStacksConfiguration returned %v and %v for a file of one repository.", held, err)
	}
	for _, refused := range []string{
		"region = \"us-east-2\"\nfedora_release = \"45\"\n[github_repositories]\nserver = \"owner/server\"\n",
		"fedora_release = \"*\"\n[github_repositories]\nserver = \"owner/server\"\n",
		"fedora_release = \"45\"\n[github_repositories]\n\"server/..\" = \"owner/server\"\n",
		"fedora_release = \"45\"\n[github_repositories]\nserver = \"server\"\n",
		"fedora_release = 45.0\n",
	} {
		if held, err := readStacksConfiguration([]byte(refused)); err == nil {
			t.Fatalf("readStacksConfiguration returned %v for %s.", held, refused)
		}
	}
}

func TestLibraryModulesTakesReplacedDirectoriesAndRequiredGitHubRepositories(t *testing.T) {
	repositories := map[string]string{"first-library": "owner/first", "second-library": "owner/second", "Go-CI-checks": "owner/Go-CI-checks"}
	for _, held := range []struct {
		goMod    string
		expected []string
	}{
		{"module server\n\nrequire (\n\tgithub.com/other/first v1.0.0\n\tgithub.com/owner/Go-CI-checks v0.0.0-1-a\n\tgithub.com/owner/second v0.0.0-1-a\n)\n", []string{"second-library"}},
		{"module server\n\nrequire github.com/owner/first v0.0.0-1-a\n", []string{"first-library"}},
		{"module server\n\nrequire github.com/owner/first v0.0.0-1-a\n\nreplace github.com/owner/first => ../first-library\n", []string{"first-library"}},
		{"module server\n\nrequire unnamed v0.0.0\n\nreplace unnamed => ../unnamed\n", []string{"unnamed"}},
		{"module server\n", nil},
	} {
		if modules := libraryModules([]byte(held.goMod), repositories); !slices.Equal(modules, held.expected) {
			t.Errorf("libraryModules returned %q for %q, and the test expected %q.", modules, held.goMod, held.expected)
		}
	}
}
