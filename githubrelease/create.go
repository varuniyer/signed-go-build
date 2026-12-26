package githubrelease

import (
	"bytes"
	"debug/buildinfo"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// contentsFile is each release's asset, which the next release compares with.
const contentsFile = "contents.txt"

// git returns what git writes for the clone, without the newlines at its end.
func git(clone string, arguments ...string) (string, error) {
	written, err := exec.Command("git", append([]string{"-C", clone}, arguments...)...).Output()
	if err != nil {
		return "", fmt.Errorf("git %s in %s failed: %w", strings.Join(arguments, " "), clone, err)
	}
	return strings.TrimRight(string(written), "\n"), nil
}

// lineValues returns the values of each name in the text's "<keyword> <name> <value>" lines of the keyword.
func lineValues(text, keyword string) map[string][]string {
	found := map[string][]string{}
	for _, line := range strings.Split(text, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 3 && fields[0] == keyword && !slices.Contains(found[fields[1]], fields[2]) {
			found[fields[1]] = append(found[fields[1]], fields[2])
		}
	}
	return found
}

// A Release is what CreateRelease releases. Dependencies holds the "dependency <name> <version>",
// "builder <name> <version>", and "website <name> <version>" lines.
type Release struct {
	Repository   string
	Clones       []string
	Dependencies string
	Assets       []Asset
}

// CreateRelease creates the repository's next release, numbered after its latest one.
func (c Client) CreateRelease(r Release) error {
	var previous githubRelease
	published, err := c.get(r.Repository, "/releases/latest", &previous)
	if err != nil {
		return err
	}
	number := 0
	if published {
		if number, err = strconv.Atoi(strings.TrimPrefix(previous.Tag, "v")); err != nil {
			return fmt.Errorf("The latest release's tag %s must be v<number>.", previous.Tag)
		}
	}
	tag := "v" + strconv.Itoa(number+1)
	contents := r.Dependencies
	for _, asset := range r.Assets {
		// A Go binary's version may end with GOEXPERIMENT names, so keep only its first field.
		if info, err := buildinfo.Read(bytes.NewReader(asset.Content)); err == nil {
			if line := "dependency Go " + strings.Fields(info.GoVersion)[0] + "\n"; !strings.Contains(contents, line) {
				contents += line
			}
		}
	}
	var names, heads []string
	for _, clone := range r.Clones {
		absolute, err := filepath.Abs(clone)
		if err == nil {
			absolute, err = filepath.EvalSymlinks(absolute)
		}
		if err != nil {
			return err
		}
		head, err := git(clone, "rev-parse", "HEAD")
		if err != nil {
			return err
		}
		names, heads = append(names, filepath.Base(absolute)), append(heads, head)
		contents += "clone " + names[len(names)-1] + " " + head + "\n"
	}
	releaseNotesLinkIfKnown := func(dependency, version string) string {
		major, _, _ := strings.Cut(version, ".")
		links := map[string]string{
			"Go":        "[release notes](https://go.dev/doc/devel/release#" + version + ")",
			"Caddy":     "[release notes](https://github.com/caddyserver/caddy/releases/tag/" + version + ")",
			"Tailscale": "[release notes](https://tailscale.com/changelog)",
			"Linux":     "[changelog](https://cdn.kernel.org/pub/linux/kernel/v" + major + ".x/ChangeLog-" + version + ")",
			"LLVM":      "[release notes](https://github.com/llvm/llvm-project/releases/tag/llvmorg-" + version + ")",
			"refpolicy": "[release notes](https://github.com/SELinuxProject/refpolicy/releases)",
			"SELinux":   "[release notes](https://github.com/SELinuxProject/selinux/releases/tag/v" + version + ")",
			"Hugo":      "[release notes](https://github.com/gohugoio/hugo/releases/tag/" + version + ")",
			"gcc":       "[changes](https://gcc.gnu.org/gcc-" + major + "/changes.html)",
			"glibc":     "[release notes](https://sourceware.org/glibc/wiki/Release/" + version + ")",
			"openssl":   "[release notes](https://github.com/openssl/openssl/releases/tag/openssl-" + version + ")",
			"python":    "[changelog](https://docs.python.org/release/" + version + "/whatsnew/changelog.html)",
			"curl":      "[changelog](https://curl.se/ch/" + version + ".html)",
			"openssh":   "[release notes](https://www.openssh.org/releasenotes.html)",
			"xz":        "[release notes](https://github.com/tukaani-project/xz/releases/tag/v" + version + ")",
			"zlib":      "[release notes](https://github.com/madler/zlib/releases/tag/v" + version + ")",
			"zstd":      "[release notes](https://github.com/facebook/zstd/releases/tag/v" + version + ")",
		}
		if link, ok := links[dependency]; ok {
			return " (" + link + ")"
		}
		return ""
	}
	notes := []string{"This is the first release. The [README](https://github.com/" + r.Repository + "/blob/" + tag + "/README.md) describes it."}
	if published {
		contentsIndex := slices.IndexFunc(previous.Assets, func(asset Asset) bool { return asset.Name == contentsFile })
		if contentsIndex < 0 {
			return fmt.Errorf("The release %s must hold %s.", previous.Tag, contentsFile)
		}
		previousContents, err := c.sendWithStatus(http.StatusOK, http.MethodGet, previous.Assets[contentsIndex].URL, "", nil)
		if err != nil {
			return err
		}
		notes = nil
		for index, clone := range r.Clones {
			previousHeads, known := lineValues(string(previousContents), "clone")[names[index]]
			if !known {
				notes = append(notes, "## "+names[index], "- The history since the previous release is unavailable, and this release holds the head "+heads[index]+".")
				continue
			}
			previousHead := previousHeads[len(previousHeads)-1]
			newer, err := git(clone, "rev-list", previousHead+".."+heads[index])
			if err != nil {
				return err
			}
			if newer == "" {
				continue
			}
			notes = append(notes, "## "+names[index])
			listedFrom, found := previousHead, false
			if index > 0 {
				origin, err := git(clone, "remote", "get-url", "origin")
				if err != nil {
					return err
				}
				var releases []githubRelease
				if _, err := c.get(strings.SplitN(r.Repository, "/", 2)[0]+"/"+path.Base(origin), "/releases?per_page=100", &releases); err != nil {
					return err
				}
				var links []string
				// rev-list names the newest commit first, so the first commit with a release is the newest released one.
				for _, commit := range strings.Split(newer, "\n") {
					for _, released := range releases {
						if released.Commit != commit || released.Draft {
							continue
						}
						if !found {
							listedFrom, found = commit, true
						}
						links = append(links, "- This includes release ["+released.Tag+"]("+released.Page+").")
					}
				}
				slices.Reverse(links)
				notes = append(notes, links...)
			}
			commits, err := git(clone, "log", "--no-merges", "--reverse", "--format=%h %s", listedFrom+".."+heads[index])
			if err != nil {
				return err
			}
			if commits != "" {
				notes = append(notes, "", "| Commit | First line |", "|---|---|")
				for _, line := range strings.Split(commits, "\n") {
					hash, subject, _ := strings.Cut(line, " ")
					// GitHub renders the entities as the characters, which keeps a subject from becoming markup.
					notes = append(notes, "| "+hash+" | "+strings.NewReplacer("&", "&amp;", "<", "&lt;", "@", "&#64;", "|", "&#124;").Replace(subject)+" |")
				}
			}
		}
		for _, section := range []struct{ keyword, heading string }{{"dependency", "## Dependencies"}, {"builder", "## Image builder"}, {"website", "## Website tools"}} {
			previousVersions, currentVersions := lineValues(string(previousContents), section.keyword), lineValues(contents, section.keyword)
			allVersions := maps.Clone(previousVersions)
			maps.Copy(allVersions, currentVersions)
			var changes []string
			for _, name := range slices.Sorted(maps.Keys(allVersions)) {
				before, after := previousVersions[name], currentVersions[name]
				if len(before) == 1 && len(after) == 1 {
					if before[0] != after[0] {
						changes = append(changes, "- "+name+" changed from "+before[0]+" to "+after[0]+releaseNotesLinkIfKnown(name, after[0])+".")
					}
					continue
				}
				// A package can be installed at several versions at once.
				for _, version := range before {
					if !slices.Contains(after, version) {
						changes = append(changes, "- "+name+" "+version+" was removed.")
					}
				}
				for _, version := range after {
					if !slices.Contains(before, version) {
						changes = append(changes, "- "+name+" "+version+" was added"+releaseNotesLinkIfKnown(name, version)+".")
					}
				}
			}
			if len(changes) > 0 {
				notes = append(append(notes, section.heading), changes...)
			}
		}
	}
	text := strings.Join(notes, "\n") + "\n"
	// GitHub takes at most 125000 characters of notes, and longer notes keep their first whole lines.
	if len(text) > 125000 {
		text = text[:strings.LastIndexByte(text[:120000], '\n')+1] + "- These notes stop at GitHub's length limit, and " +
			contentsFile + " holds this release's dependency versions and clone heads.\n"
	}
	// The release stays a draft until GitHub holds every asset.
	// json.Marshal of a map of strings and a bool succeeds.
	body, _ := json.Marshal(map[string]any{"draft": true, "tag_name": tag, "name": tag, "target_commitish": heads[0], "body": text})
	responseBody, err := c.sendWithStatus(http.StatusCreated, http.MethodPost, apiBase+r.Repository+"/releases", "application/json", body)
	if err != nil {
		return err
	}
	var created struct {
		URL       string `json:"url"`
		UploadURL string `json:"upload_url"`
	}
	if err := json.Unmarshal(responseBody, &created); err != nil {
		return err
	}
	// The upload URL ends with the template {?name,label}.
	for _, asset := range append(r.Assets, Asset{Name: contentsFile, Content: []byte(contents)}) {
		if _, err := c.sendWithStatus(http.StatusCreated, http.MethodPost, strings.Split(created.UploadURL, "{")[0]+"?name="+url.QueryEscape(asset.Name),
			"application/octet-stream", asset.Content); err != nil {
			return err
		}
	}
	_, err = c.sendWithStatus(http.StatusOK, http.MethodPatch, created.URL, "application/json", []byte(`{"draft":false}`))
	return err
}
