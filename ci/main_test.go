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
		f.writes = append(f.writes, form.Get("Action"))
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

func newFakeRegion() (*fakeRegion, aws.Client) {
	region := &fakeRegion{
		Account: &awsfake.Account{Parameters: map[string]string{}, Files: map[string][]byte{"server/go.mod": []byte(`module server

go 1.27

require (
	Go-CI-checks v0.0.0
	first-library v0.0.0
	second-library v0.0.0
	signed-go-build v0.0.0
)

replace (
	Go-CI-checks => ../Go-CI-checks
	first-library => ../first-library
	signed-go-build => ../signed-go-build
)

replace second-library => ../second-library
`)}},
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
	return region, aws.Client{Region: "us-east-2", Credentials: aws.Credentials{AccessKeyID: "id", SecretAccessKey: "secret"}, HTTPClient: &http.Client{Transport: region}}
}

func TestStoreTokenWritesTheRepositorysParameterOnlyForAnotherToken(t *testing.T) {
	region, client := newFakeRegion()
	for _, step := range []struct {
		token   string
		written bool
	}{{"first-token", true}, {"first-token", false}, {"second-token", true}} {
		writes := len(region.writes)
		written, err := storeToken(client, "server", step.token)
		if err != nil || written != step.written || (len(region.writes) > writes) != step.written {
			t.Fatalf("storeToken with %s returned %v and %v after %d writes, and the test expected %v.", step.token, written, err, len(region.writes)-writes, step.written)
		}
		if held := region.Parameters["/signed-go-build/server/github-token"]; held != step.token {
			t.Fatalf("Parameter Store holds %q after storeToken with %s.", held, step.token)
		}
	}
}

func TestDeployStackCreatesTheStackAndUpdatesItOnlyWhenItDiffers(t *testing.T) {
	region, client := newFakeRegion()
	pauses := 0
	deploy := func() (string, error) {
		return deployStack(client, "server", "owner/server", "45", func() { pauses++ })
	}
	committed, err := os.ReadFile("infrastructure.yaml")
	if err != nil {
		t.Fatal(err)
	}
	expected := map[string]string{
		"Repository": "server", "GitHubRepository": "owner/server", "GitHubTokenParameter": "/signed-go-build/server/github-token",
		"SignedGoBuildRepository": "signed-go-build", "GoCIChecksRepository": "Go-CI-checks",
		"ModuleRepositories": "first-library,second-library", "VpcId": "vpc-default", "ImageId": "ami-newest-45",
	}
	expectStack := func(step string, writes ...string) {
		t.Helper()
		if !slices.Equal(region.writes, writes) {
			t.Fatalf("After %s the region received the writes %v, and the test expected %v.", step, region.writes, writes)
		}
		deployed := region.stacks[len(region.stacks)-1]
		if deployed.name != "signed-go-build-server" || deployed.template != string(committed) || !maps.Equal(deployed.parameters, expected) || !slices.Equal(deployed.capabilities, []string{"CAPABILITY_IAM"}) {
			t.Fatalf("After %s the stack %s has the parameters %v and the capabilities %v, with a template of %d bytes.", step, deployed.name, deployed.parameters, deployed.capabilities, len(deployed.template))
		}
	}

	region.operationStatuses = []string{"CREATE_IN_PROGRESS", "CREATE_IN_PROGRESS", "CREATE_COMPLETE"}
	if result, err := deploy(); err != nil || !strings.Contains(result, "CreateStack") || pauses != 2 {
		t.Fatalf("The first deploy returned %q and %v after %d pauses.", result, err, pauses)
	}
	expectStack("the first deploy", "CreateStack")

	if result, err := deploy(); err != nil || !strings.Contains(result, "stays as it is") {
		t.Fatalf("A deploy of an unchanged stack returned %q and %v.", result, err)
	}
	expectStack("a deploy of an unchanged stack", "CreateStack")

	region.images = append(region.images, fakeImage{fedoraAccount, "Fedora-Cloud-Base-AmazonEC2.aarch64-45-20261230.0", "ami-released-later", "2026-12-30T07:00:00.000Z"})
	expected["ImageId"] = "ami-released-later"
	region.operationStatuses = []string{"UPDATE_IN_PROGRESS", "UPDATE_COMPLETE_CLEANUP_IN_PROGRESS", "UPDATE_COMPLETE"}
	if result, err := deploy(); err != nil || !strings.Contains(result, "UpdateStack") || pauses != 4 {
		t.Fatalf("A deploy after a newer AMI returned %q and %v after %d pauses.", result, err, pauses)
	}
	expectStack("a deploy after a newer AMI", "CreateStack", "UpdateStack")

	region.stacks[len(region.stacks)-1].template = "An earlier template"
	if result, err := deploy(); err != nil || !strings.Contains(result, "UpdateStack") {
		t.Fatalf("A deploy over another template returned %q and %v.", result, err)
	}
	expectStack("a deploy over another template", "CreateStack", "UpdateStack", "UpdateStack")

	region.stacks[len(region.stacks)-1].parameters["GitHubRepository"] = "owner/another"
	region.operationStatuses = []string{"UPDATE_IN_PROGRESS", "UPDATE_ROLLBACK_COMPLETE"}
	if result, err := deploy(); err == nil || !strings.Contains(err.Error(), "UPDATE_ROLLBACK_COMPLETE") {
		t.Fatalf("A deploy that CloudFormation rolled back returned %q and %v.", result, err)
	}
}

func TestDeployStackStopsWithoutADefaultVPCOrAnAMIOfTheRelease(t *testing.T) {
	region, client := newFakeRegion()
	if result, err := deployStack(client, "server", "owner/server", "44", func() {}); err == nil || !strings.Contains(err.Error(), "Fedora Cloud 44") {
		t.Fatalf("A deploy for a release without an AMI returned %q and %v.", result, err)
	}
	region.defaultVPCs = nil
	if result, err := deployStack(client, "server", "owner/server", "45", func() {}); err == nil || !strings.Contains(err.Error(), "default VPC") {
		t.Fatalf("A deploy without a default VPC returned %q and %v.", result, err)
	}
	if len(region.writes) != 0 {
		t.Fatalf("The stopped deploys sent the writes %v.", region.writes)
	}
}
