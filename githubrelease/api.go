// Package githubrelease creates GitHub releases whose notes list what changed since the previous release, records a
// commit's status, and takes the GitHub App's tokens for both.
package githubrelease

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

const (
	apiHost = "https://api.github.com"
	apiBase = apiHost + "/repos/"
)

// A Client calls GitHub's REST API under a token, which it sends only in the Authorization header.
type Client struct {
	Token      string
	HTTPClient *http.Client
}

func (c Client) send(method, address, contentType string, body []byte) (int, []byte, error) {
	request, err := http.NewRequest(method, address, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	request.Header.Set("Authorization", "Bearer "+c.Token)
	// GitHub answers an asset's URL with its bytes only when the Accept header is application/octet-stream.
	if method == http.MethodGet && strings.Contains(address, "/releases/assets/") {
		request.Header.Set("Accept", "application/octet-stream")
	} else {
		request.Header.Set("Accept", "application/vnd.github+json")
	}
	request.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	response, err := c.HTTPClient.Do(request)
	if err != nil {
		return 0, nil, err
	}
	defer response.Body.Close()
	responseBody, err := io.ReadAll(response.Body)
	return response.StatusCode, responseBody, err
}

func statusError(method, address string, status int, responseBody []byte) error {
	return fmt.Errorf("GitHub answered %s %s with %d: %s", method, address, status, responseBody)
}

// sendWithStatus returns an error unless GitHub answers with the status.
func (c Client) sendWithStatus(status int, method, address, contentType string, body []byte) ([]byte, error) {
	got, responseBody, err := c.send(method, address, contentType, body)
	if err == nil && got != status {
		err = statusError(method, address, got, responseBody)
	}
	return responseBody, err
}

// CreateCommitStatus records a state for the commit, one of error, failure, pending, and success, which GitHub shows
// beside the commit under the context's name. https://docs.github.com/en/rest/commits/statuses
func (c Client) CreateCommitStatus(repository, commit, state, context, description string) error {
	body, err := json.Marshal(map[string]string{"state": state, "context": context, "description": description})
	if err != nil {
		return err
	}
	_, err = c.sendWithStatus(http.StatusCreated, http.MethodPost, apiBase+repository+"/statuses/"+commit, "application/json", body)
	return err
}

type githubRelease struct {
	Tag    string  `json:"tag_name"`
	Commit string  `json:"target_commitish"`
	Page   string  `json:"html_url"`
	Draft  bool    `json:"draft"`
	Assets []Asset `json:"assets"`
}

// get decodes the responseBody at the repository's path, and returns false where GitHub answers that it lacks it.
func (c Client) get(repository, resource string, into any) (bool, error) {
	address := apiBase + repository + resource
	status, responseBody, err := c.send(http.MethodGet, address, "", nil)
	if err != nil || status == http.StatusNotFound {
		return false, err
	}
	if status != http.StatusOK {
		return false, statusError(http.MethodGet, address, status, responseBody)
	}
	return true, json.Unmarshal(responseBody, into)
}

// An Asset is a file of a release. A published one has a URL, and one to upload has its content.
type Asset struct {
	Name    string `json:"name"`
	URL     string `json:"url"`
	Content []byte `json:"-"`
}
