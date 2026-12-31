// Package awsfake answers the AWS requests of the tests.
package awsfake

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"io"
	"net/http"
)

// An Account answers KMS with one key, S3 with the objects it holds under their paths, CodeCommit with the head of
// each repository's main branch and with the files of that branch under REPOSITORY/PATH, and Parameter Store with
// the parameters it holds. It is the transport of a test's HTTP client.
type Account struct {
	Key        *ecdsa.PrivateKey
	Objects    map[string][]byte
	Heads      map[string]string
	Files      map[string][]byte
	Parameters map[string]string
}

func (f *Account) RoundTrip(request *http.Request) (*http.Response, error) {
	var body []byte
	if request.Body != nil {
		var err error
		if body, err = io.ReadAll(request.Body); err != nil {
			return nil, err
		}
	}
	answer := func(status int, content []byte) (*http.Response, error) {
		return &http.Response{StatusCode: status, Status: http.StatusText(status), Body: io.NopCloser(bytes.NewReader(content))}, nil
	}
	switch request.Header.Get("x-amz-target") {
	case "TrentService.Sign":
		var signRequest struct{ Message []byte }
		if err := json.Unmarshal(body, &signRequest); err != nil {
			return nil, err
		}
		signature, err := ecdsa.SignASN1(rand.Reader, f.Key, signRequest.Message)
		if err != nil {
			return nil, err
		}
		content, err := json.Marshal(map[string][]byte{"Signature": signature})
		if err != nil {
			return nil, err
		}
		return answer(http.StatusOK, content)
	case "TrentService.GetPublicKey":
		public, err := x509.MarshalPKIXPublicKey(&f.Key.PublicKey)
		if err != nil {
			return nil, err
		}
		content, err := json.Marshal(map[string][]byte{"PublicKey": public})
		if err != nil {
			return nil, err
		}
		return answer(http.StatusOK, content)
	case "CodeCommit_20150413.GetBranch":
		var branchRequest struct{ RepositoryName string }
		if err := json.Unmarshal(body, &branchRequest); err != nil {
			return nil, err
		}
		content, err := json.Marshal(map[string]map[string]string{"branch": {"commitId": f.Heads[branchRequest.RepositoryName]}})
		if err != nil {
			return nil, err
		}
		return answer(http.StatusOK, content)
	case "CodeCommit_20150413.GetFile":
		var fileRequest struct{ RepositoryName, FilePath string }
		if err := json.Unmarshal(body, &fileRequest); err != nil {
			return nil, err
		}
		content, err := json.Marshal(map[string][]byte{"fileContent": f.Files[fileRequest.RepositoryName+"/"+fileRequest.FilePath]})
		if err != nil {
			return nil, err
		}
		return answer(http.StatusOK, content)
	case "AmazonSSM.PutParameter":
		var parameter struct{ Name, Value string }
		if err := json.Unmarshal(body, &parameter); err != nil {
			return nil, err
		}
		f.Parameters[parameter.Name] = parameter.Value
		return answer(http.StatusOK, []byte("{}"))
	case "AmazonSSM.GetParameters":
		var parametersRequest struct{ Names []string }
		if err := json.Unmarshal(body, &parametersRequest); err != nil {
			return nil, err
		}
		found := []map[string]string{}
		for _, name := range parametersRequest.Names {
			if value, ok := f.Parameters[name]; ok {
				found = append(found, map[string]string{"Name": name, "Value": value})
			}
		}
		content, err := json.Marshal(map[string]any{"Parameters": found})
		if err != nil {
			return nil, err
		}
		return answer(http.StatusOK, content)
	}
	held, ok := f.Objects[request.URL.Path]
	if request.Method == "PUT" {
		if ok && request.Header.Get("if-none-match") == "*" {
			return answer(http.StatusPreconditionFailed, nil)
		}
		f.Objects[request.URL.Path] = body
		return answer(http.StatusOK, nil)
	}
	if !ok {
		return answer(http.StatusNotFound, nil)
	}
	return answer(http.StatusOK, held)
}
