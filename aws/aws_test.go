package aws

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

// A transport answers a test's requests in place of AWS.
type transport func(*http.Request) (*http.Response, error)

func (t transport) RoundTrip(request *http.Request) (*http.Response, error) { return t(request) }

func answer(status int, content string) *http.Response {
	return &http.Response{StatusCode: status, Status: http.StatusText(status), Body: io.NopCloser(strings.NewReader(content))}
}

func TestCallEC2SendsAFormAndReadsXML(t *testing.T) {
	var sent *http.Request
	var form string
	client := Client{Region: "us-east-2", HTTPClient: &http.Client{Transport: transport(func(request *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(request.Body)
		sent, form = request, string(body)
		return answer(http.StatusOK, "<CreateSnapshotResponse><snapshotId>snap-1</snapshotId></CreateSnapshotResponse>"), err
	})}}
	var reply struct {
		SnapshotID string `xml:"snapshotId"`
	}
	if err := client.CallEC2("CreateSnapshot", &reply, "VolumeId", "vol-1"); err != nil || reply.SnapshotID != "snap-1" {
		t.Fatalf("CallEC2 returned %v and the snapshot %q.", err, reply.SnapshotID)
	}
	if sent.Method != "POST" || sent.URL.String() != "https://ec2.us-east-2.amazonaws.com/" || form != "Action=CreateSnapshot&Version=2016-11-15&VolumeId=vol-1" ||
		sent.Header.Get("content-type") != "application/x-www-form-urlencoded" || !strings.Contains(sent.Header.Get("Authorization"), "/us-east-2/ec2/aws4_request") {
		t.Errorf("CallEC2 sent %s %s with %q and the headers %v.", sent.Method, sent.URL, form, sent.Header)
	}
	if err := client.CallEC2("DeleteSnapshot", nil, "SnapshotId", "snap-1"); err != nil {
		t.Errorf("CallEC2 without a reply returned %v.", err)
	}
	client.HTTPClient.Transport = transport(func(*http.Request) (*http.Response, error) {
		return answer(http.StatusBadRequest, "refused"), nil
	})
	if err := client.CallEC2("DeleteSnapshot", nil); err == nil {
		t.Error("CallEC2 passed over a refusal.")
	}
}

func TestHoldsObjectReadsAnAbsentObjectFromItsStatus(t *testing.T) {
	for status, test := range map[int]struct{ held, fails bool }{
		http.StatusOK: {held: true}, http.StatusNotFound: {}, http.StatusForbidden: {}, http.StatusInternalServerError: {fails: true},
	} {
		client := Client{Region: "us-east-2", HTTPClient: &http.Client{Transport: transport(func(request *http.Request) (*http.Response, error) {
			if request.Method != "GET" || request.URL.String() != "https://logs.s3.us-east-2.amazonaws.com/runs/r/boot/passed" {
				t.Errorf("HoldsObject sent %s %s.", request.Method, request.URL)
			}
			return answer(status, ""), nil
		})}}
		if held, err := client.HoldsObject("logs", "runs/r/boot/passed"); held != test.held || (err != nil) != test.fails {
			t.Errorf("At status %d HoldsObject returned %v %v.", status, held, err)
		}
	}
}
