package githubrelease

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A fakeGitHub answers each "METHOD URL" with its response, and keeps each request's body.
type fakeGitHub struct {
	responses, bodies map[string]string
}

func (f fakeGitHub) RoundTrip(request *http.Request) (*http.Response, error) {
	line := request.Method + " " + request.URL.String()
	if request.Body != nil {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			return nil, err
		}
		f.bodies[line] = string(body)
	}
	status := http.StatusOK
	if request.Method == http.MethodPost {
		status = http.StatusCreated
	}
	responseBody, ok := f.responses[line]
	if !ok {
		status = http.StatusNotFound
	}
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(responseBody))}, nil
}

func TestCreateReleaseLinksProjectReleasesAndListsTheRest(t *testing.T) {
	root := t.TempDir()
	// commit makes a clone on its first call, and returns the new commit.
	commit := func(clone, subject string) string {
		t.Helper()
		directory := filepath.Join(root, clone)
		if _, err := os.Stat(directory); err != nil {
			for _, arguments := range [][]string{{"init", "-q", directory}, {"-C", directory, "remote", "add", "origin", "https://host/v1/repos/" + clone}} {
				if written, err := exec.Command("git", arguments...).CombinedOutput(); err != nil {
					t.Fatal(string(written), err)
				}
			}
		}
		if _, err := git(directory, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "commit", "-q", "--allow-empty", "--no-verify", "-m", subject); err != nil {
			t.Fatal(err)
		}
		head, err := git(directory, "rev-parse", "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		return head
	}
	// The commits' order decides which ones are new, and the fake responses below name them by these hashes.
	oldMain, oldProject := commit("main", "one"), commit("project", "one")
	commit("main", "a <b> @c")
	released := commit("project", "released")
	commit("project", "unreleased")
	fake := fakeGitHub{map[string]string{
		"GET " + apiBase + "o/main/releases/latest":          `{"tag_name":"v4","assets":[{"name":"contents.txt","url":"` + apiBase + `o/main/releases/assets/7"}]}`,
		"GET " + apiBase + "o/main/releases/assets/7":        "dependency Go go1.27.4\nclone main " + oldMain + "\nclone project " + oldProject + "\n",
		"GET " + apiBase + "o/project/releases?per_page=100": `[{"tag_name":"v2","target_commitish":"` + released + `","html_url":"https://page/v2"}]`,
		"POST " + apiBase + "o/main/releases":                `{"url":"` + apiBase + `o/main/releases/8","upload_url":"https://uploads/assets{?name,label}"}`,
		"POST https://uploads/assets?name=contents.txt":      `{}`,
		"PATCH " + apiBase + "o/main/releases/8":             `{}`,
	}, map[string]string{}}
	err := Client{"secret", &http.Client{Transport: fake}}.CreateRelease(Release{Repository: "o/main", Clones: []string{filepath.Join(root, "main"), filepath.Join(root, "project")}, Dependencies: "dependency Go go1.27.5\n"})
	if err != nil {
		t.Fatal(err)
	}
	var created struct {
		Tag  string `json:"tag_name"`
		Body string
	}
	if err := json.Unmarshal([]byte(fake.bodies["POST "+apiBase+"o/main/releases"]), &created); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(created.Body), "\n")
	wanted := []string{"## main", "", "| Commit | First line |", "|---|---|", "| ", "## project", "- This includes release [v2](https://page/v2).", "", "| Commit | First line |", "|---|---|", "| ",
		"## Dependencies", "- Go changed from go1.27.4 to go1.27.5 ([release notes](https://go.dev/doc/devel/release#go1.27.5))."}
	if created.Tag != "v5" || len(lines) != len(wanted) {
		t.Fatalf("The release %s has the notes %q.", created.Tag, lines)
	}
	for _, subject := range []string{"| a &lt;b> &#64;c |", "| unreleased |"} {
		if !strings.Contains(created.Body, subject) {
			t.Errorf("The notes %q should hold %q.", created.Body, subject)
		}
	}
	for index, line := range lines {
		if !strings.HasPrefix(line, wanted[index]) || (wanted[index] == "" && line != "") {
			t.Errorf("The note %q should start with %q.", line, wanted[index])
		}
	}
}
