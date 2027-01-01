package main

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"encoding/xml"
	"errors"
	"io"
	"log"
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
	"signed-go-build/githubrelease"

	"github.com/tink-crypto/tink-go/v2/kwp/subtle"
)

type fakeImage struct{ owner, name, id, creationDate string }

type fakeStack struct {
	name, template string
	parameters     map[string]string
	capabilities   []string
	// DescribeStacks answers the statuses in turn, and the last of them from then on.
	statuses []string
}

type roundTrip func(*http.Request) (*http.Response, error)

func (r roundTrip) RoundTrip(request *http.Request) (*http.Response, error) { return r(request) }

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
	if request.Header.Get("x-amz-target") != "" {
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
		Account: &awsfake.Account{Files: map[string][]byte{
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

// A fakeKeyStore answers KMS, and it answers GitHub for an App whose installation holds owner/installed alone. Its keys
// hold the private halves that the command imported. An import fails while refuses is set.
type fakeKeyStore struct {
	*awsfake.Account
	wrapping *rsa.PrivateKey
	keys     map[string]*rsa.PrivateKey
	aliases  [][2]string
	refuses  bool
	writes   []string
}

func (f *fakeKeyStore) RoundTrip(request *http.Request) (*http.Response, error) {
	answer := func(status int, content any) (*http.Response, error) {
		encoded, err := json.Marshal(content)
		return &http.Response{StatusCode: status, Status: http.StatusText(status), Body: io.NopCloser(bytes.NewReader(encoded))}, err
	}
	if request.URL.Host == "api.github.com" {
		parts := strings.Split(strings.TrimPrefix(request.Header.Get("Authorization"), "Bearer "), ".")
		signature, err := base64.RawURLEncoding.DecodeString(parts[len(parts)-1])
		if err != nil {
			return nil, err
		}
		digest := sha256.Sum256([]byte(strings.Join(parts[:len(parts)-1], ".")))
		if err := rsa.VerifyPKCS1v15(&f.keys[f.target()].PublicKey, crypto.SHA256, digest[:], signature); err != nil {
			return answer(http.StatusUnauthorized, "")
		}
		switch request.URL.Path {
		case "/repos/owner/installed/installation":
			return answer(http.StatusOK, map[string]int{"id": 7})
		case "/app/installations/7/access_tokens":
			return answer(http.StatusCreated, map[string]string{"token": "token"})
		}
		return answer(http.StatusNotFound, "")
	}
	action, ok := strings.CutPrefix(request.Header.Get("x-amz-target"), "TrentService.")
	if !ok {
		if action == "AmazonSSM.PutParameter" {
			f.writes = append(f.writes, action)
		}
		return f.Account.RoundTrip(request)
	}
	var asked struct {
		KeyId, KeySpec, Origin, AliasName, TargetKeyId, Marker string
		EncryptedKeyMaterial, Message                          []byte
	}
	if err := json.NewDecoder(request.Body).Decode(&asked); err != nil {
		return nil, err
	}
	empty := &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}
	switch action {
	case "ListAliases":
		// Each page holds one alias, so a caller finds an alias only when it reads every page.
		page, _ := strconv.Atoi(asked.Marker)
		reply := map[string]any{"Aliases": []map[string]string{}, "Truncated": page+1 < len(f.aliases), "NextMarker": strconv.Itoa(page + 1)}
		if page < len(f.aliases) {
			reply["Aliases"] = []map[string]string{{"AliasName": f.aliases[page][0], "TargetKeyId": f.aliases[page][1]}}
		}
		return answer(http.StatusOK, reply)
	case "GetPublicKey":
		public, err := x509.MarshalPKIXPublicKey(&f.keys[asked.KeyId].PublicKey)
		if err != nil {
			return nil, err
		}
		return answer(http.StatusOK, map[string][]byte{"PublicKey": public})
	case "Sign":
		digest := sha256.Sum256(asked.Message)
		signature, err := rsa.SignPKCS1v15(nil, f.keys[f.target()], crypto.SHA256, digest[:])
		if err != nil {
			return nil, err
		}
		return answer(http.StatusOK, map[string][]byte{"Signature": signature})
	case "GetParametersForImport":
		public, err := x509.MarshalPKIXPublicKey(&f.wrapping.PublicKey)
		if err != nil {
			return nil, err
		}
		return answer(http.StatusOK, map[string][]byte{"PublicKey": public, "ImportToken": []byte("import")})
	case "CreateKey":
		id := "key-" + strconv.Itoa(len(f.keys)+1)
		f.keys[id], f.writes = nil, append(f.writes, action+" "+asked.KeySpec+" "+asked.Origin)
		return answer(http.StatusOK, map[string]any{"KeyMetadata": map[string]string{"KeyId": id}})
	case "ImportKeyMaterial":
		if f.refuses {
			return answer(http.StatusBadRequest, "refused")
		}
		aesKey, err := rsa.DecryptOAEP(sha256.New(), nil, f.wrapping, asked.EncryptedKeyMaterial[:f.wrapping.Size()], nil)
		if err != nil {
			return nil, err
		}
		wrapper, err := subtle.NewKWP(aesKey)
		if err != nil {
			return nil, err
		}
		content, err := wrapper.Unwrap(asked.EncryptedKeyMaterial[f.wrapping.Size():])
		if err != nil {
			return nil, err
		}
		parsed, err := x509.ParsePKCS8PrivateKey(content)
		if err != nil {
			return nil, err
		}
		f.keys[asked.KeyId] = parsed.(*rsa.PrivateKey)
		f.writes = append(f.writes, action+" "+asked.KeyId)
		return empty, nil
	case "CreateAlias":
		f.aliases = append(f.aliases, [2]string{asked.AliasName, asked.TargetKeyId})
	case "UpdateAlias":
		f.aliases[len(f.aliases)-1][1] = asked.TargetKeyId
	case "ScheduleKeyDeletion":
		f.writes = append(f.writes, action+" "+asked.KeyId)
		return answer(http.StatusOK, struct{}{})
	}
	f.writes = append(f.writes, action+" "+asked.TargetKeyId)
	return empty, nil
}

// target returns the key that the App's alias names.
func (f *fakeKeyStore) target() string {
	return f.aliases[slices.IndexFunc(f.aliases, func(alias [2]string) bool { return alias[0] == githubrelease.AppKeyAlias })][1]
}

func TestStoreAppImportsEachKeyOnceAndDeletesTheKeyThatItReplaces(t *testing.T) {
	generate := func(bits int) (*rsa.PrivateKey, []byte) {
		key, err := rsa.GenerateKey(rand.Reader, bits)
		if err != nil {
			t.Fatal(err)
		}
		return key, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	}
	wrapping, _ := generate(4096)
	first, firstFile := generate(2048)
	second, secondFile := generate(2048)
	store := &fakeKeyStore{Account: &awsfake.Account{Parameters: map[string]string{}}, wrapping: wrapping, keys: map[string]*rsa.PrivateKey{}, aliases: [][2]string{{"alias/another", "key-of-another"}}}
	for _, step := range []struct {
		name, clientID string
		file           []byte
		refuses, fails bool
		holds          *rsa.PrivateKey
		writes         []string
	}{
		{"a file without a key", "client", []byte("text"), false, true, nil, nil},
		{"a refused import", "client", firstFile, true, true, nil, []string{"CreateKey RSA_2048 EXTERNAL", "ScheduleKeyDeletion key-1"}},
		{"the first key", "client", firstFile, false, false, first, []string{"CreateKey RSA_2048 EXTERNAL", "ImportKeyMaterial key-2", "CreateAlias key-2", "AmazonSSM.PutParameter"}},
		{"the same key again", "client", firstFile, false, false, first, nil},
		{"another client ID", "other", firstFile, false, false, first, []string{"AmazonSSM.PutParameter"}},
		{"a refused second key", "other", secondFile, true, true, first, []string{"CreateKey RSA_2048 EXTERNAL", "ScheduleKeyDeletion key-3"}},
		{"a second key", "other", secondFile, false, false, second, []string{"CreateKey RSA_2048 EXTERNAL", "ImportKeyMaterial key-4", "UpdateAlias key-4", "ScheduleKeyDeletion key-2"}},
	} {
		store.writes, store.refuses = nil, step.refuses
		if err := storeApp(aws.Client{Region: "r", HTTPClient: &http.Client{Transport: store}}, []string{"owner/installed", "owner/other"}, step.clientID, step.file); (err != nil) != step.fails {
			t.Fatalf("storeApp with %s returned %v.", step.name, err)
		}
		if !slices.Equal(store.writes, step.writes) {
			t.Fatalf("storeApp with %s sent the writes %q, and the test expected %q.", step.name, store.writes, step.writes)
		}
		if step.holds != nil && !store.keys[store.target()].Equal(step.holds) {
			t.Fatalf("After %s the alias names another key.", step.name)
		}
	}
	if store.Parameters[githubrelease.AppClientIDParameter] != "other" {
		t.Errorf("Parameter Store holds %v.", store.Parameters)
	}
}

func TestSetGitHubAppPrintsTheOwnersAddressBeforeItAsks(t *testing.T) {
	var printed bytes.Buffer
	log.SetOutput(&printed)
	defer log.SetOutput(os.Stderr)
	// The missing key file stops the command after its last question, so it sends AWS nothing.
	err := setGitHubApp(aws.Client{}, []string{"owner/a", "owner/b"}, strings.NewReader("client\n"+t.TempDir()+"/missing.pem\n"))
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("setGitHubApp returned %v.", err)
	}
	_, rest, _ := strings.Cut(printed.String(), "https://github.com/settings/apps/new?")
	query, questions, _ := strings.Cut(rest, "\n")
	parameters, err := url.ParseQuery(query)
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{"name": "owner-signed-go-build", "url": "https://github.com/owner", "public": "false", "webhook_active": "false", "contents": "write", "statuses": "write"} {
		if parameters.Get(name) != value {
			t.Errorf("The address holds %q as %s.", parameters.Get(name), name)
		}
	}
	if !strings.Contains(questions, "Enter the client ID") || !strings.Contains(questions, "private key: ") {
		t.Errorf("After the address the command printed %q.", questions)
	}
	for name, failure := range map[string]error{
		"two owners":      setGitHubApp(aws.Client{}, []string{"one/a", "two/b"}, strings.NewReader("")),
		"an empty answer": setGitHubApp(aws.Client{}, []string{"owner/a"}, strings.NewReader("\n")),
	} {
		if failure == nil {
			t.Errorf("setGitHubApp accepted %s.", name)
		}
	}
}

func TestDeployStacksCreatesEachStackAfterItsModulesAndUpdatesOnlyAStackThatDiffers(t *testing.T) {
	region, client, held := newFakeRegion()
	pauses := 0
	// Each pause ends the sign-in before it, so a request under an older key fails.
	signedInKey := client.Credentials.AccessKeyID
	client.HTTPClient.Transport = roundTrip(func(request *http.Request) (*http.Response, error) {
		if !strings.Contains(request.Header.Get("Authorization"), "Credential="+signedInKey+"/") {
			return nil, errors.New("The request's sign-in has expired.")
		}
		return region.RoundTrip(request)
	})
	pauseAndExportCredentials := func() (aws.Credentials, error) {
		pauses++
		signedInKey = "id-" + strconv.Itoa(pauses)
		return aws.Credentials{AccessKeyID: signedInKey, SecretAccessKey: "secret"}, nil
	}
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
		client.Credentials.AccessKeyID = signedInKey
		if err := deployStacks(client, held, pauseAndExportCredentials); err != nil {
			t.Fatalf("%s returned %v.", step, err)
		}
		if !slices.Equal(region.writes[sent:], writes) {
			t.Fatalf("%s sent the writes %v, and the test expected %v.", step, region.writes[sent:], writes)
		}
		for repository, expected := range map[string][3]string{"server": {"owner/server", "first-library,second-library", "cron(40 22 * * ? *)"}, "first-library": {"owner/first", "second-library", "cron(20 22 * * ? *)"}, "second-library": {"owner/second", "", "cron(0 22 * * ? *)"}} {
			parameters := map[string]string{
				"Repository": repository, "GitHubRepository": expected[0],
				"SignedGoBuildRepository": "signed-go-build", "GoCIChecksRepository": "Go-CI-checks",
				"ModuleRepositories": expected[1], "DailySchedule": expected[2], "VpcId": "vpc-default", "ImageId": image,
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
	client.Credentials.AccessKeyID = signedInKey
	if err := deployStacks(client, held, pauseAndExportCredentials); err == nil || !strings.Contains(err.Error(), "UPDATE_ROLLBACK_COMPLETE") || !slices.Equal(region.writes[sent:], []string{"UpdateStack signed-go-build-first-library"}) {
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
		if err := deployStacks(client, held, nil); err == nil || !strings.Contains(err.Error(), stop.failure) || len(region.writes) != 0 {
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
