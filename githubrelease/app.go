package githubrelease

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"time"

	"signed-go-build/aws"
)

// KMS holds the GitHub App's private key under this alias, and Parameter Store its client ID under this name.
const (
	AppKeyAlias          = "alias/signed-go-build-github-app"
	AppClientIDParameter = "/signed-go-build/github-app/client-id"
)

// RepositoryToken returns a token of the GitHub App that holds the named permissions, such as contents, with write
// access on the one repository, and that GitHub ends after an hour. It returns false while Parameter Store lacks the
// App's client ID, and for a repository outside the App's installation.
func RepositoryToken(client aws.Client, repository string, permissions ...string) (string, bool, error) {
	var held struct{ Parameters []struct{ Value string } }
	if err := client.Call("ssm", "AmazonSSM.GetParameters", map[string]any{"Names": []string{AppClientIDParameter}}, &held); err != nil || len(held.Parameters) == 0 {
		return "", false, err
	}
	// GitHub takes a JSON Web Token for at most ten minutes, and advises an issue time a minute in the past.
	now := time.Now()
	claims, err := json.Marshal(map[string]any{"iss": held.Parameters[0].Value, "iat": now.Add(-time.Minute).Unix(), "exp": now.Add(5 * time.Minute).Unix()})
	if err != nil {
		return "", false, err
	}
	signed := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + base64.RawURLEncoding.EncodeToString(claims)
	var reply struct{ Signature []byte }
	if err := client.Call("kms", "TrentService.Sign", map[string]any{"KeyId": AppKeyAlias, "Message": []byte(signed), "MessageType": "RAW", "SigningAlgorithm": "RSASSA_PKCS1_V1_5_SHA_256"}, &reply); err != nil {
		return "", false, err
	}
	app := Client{Token: signed + "." + base64.RawURLEncoding.EncodeToString(reply.Signature), HTTPClient: client.HTTPClient}
	var installation struct {
		ID int64 `json:"id"`
	}
	if installed, err := app.get(repository, "/installation", &installation); err != nil || !installed {
		return "", false, err
	}
	access := map[string]string{}
	for _, permission := range permissions {
		access[permission] = "write"
	}
	body, err := json.Marshal(map[string]any{"repositories": []string{path.Base(repository)}, "permissions": access})
	if err != nil {
		return "", false, err
	}
	responseBody, err := app.sendWithStatus(http.StatusCreated, http.MethodPost, fmt.Sprintf("%s/app/installations/%d/access_tokens", apiHost, installation.ID), "application/json", body)
	if err != nil {
		return "", false, err
	}
	var created struct {
		Token string `json:"token"`
	}
	err = json.Unmarshal(responseBody, &created)
	return created.Token, err == nil, err
}
