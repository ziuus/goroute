package upstream

import (
	"net/http"
	"testing"
	"time"
)

// The expected Authorization header was produced by an independent SigV4
// implementation (AWS's published algorithm) for this exact request, so this
// pins the canonical-request and key-derivation steps.
func TestSignV4MatchesReferenceSignature(t *testing.T) {
	payload := []byte(`{"inputText":"hello"}`)
	req, err := http.NewRequest(http.MethodPost,
		"https://bedrock-runtime.us-east-1.amazonaws.com/model/amazon.titan-embed-text-v2%3A0/invoke",
		nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")

	SignV4(req, payload, "us-east-1", "bedrock", AWSCredentials{
		AccessKeyID:     "AKIDEXAMPLE",
		SecretAccessKey: "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY",
	}, time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))

	want := "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20261129/us-east-1/bedrock/aws4_request, " +
		"SignedHeaders=content-type;host;x-amz-content-sha256;x-amz-date, " +
		"Signature=65810d5f174542f804dbb720f5b11faccebdc16a30d385e53aa852fbdb0caeb8"
	if got := req.Header.Get("Authorization"); got != want {
		t.Errorf("authorization =\n%s\nwant\n%s", got, want)
	}
	if got := req.Header.Get("X-Amz-Date"); got != "20261129T120000Z" {
		t.Errorf("x-amz-date = %q", got)
	}
	if got := req.Header.Get("X-Amz-Content-Sha256"); got != "f0bfe64650594de57d7069c7308b526dccb71b73901f1ee0fda8bb8dff7481c6" {
		t.Errorf("x-amz-content-sha256 = %q", got)
	}
}

func TestSignV4IncludesSessionToken(t *testing.T) {
	req, err := http.NewRequest(http.MethodPost,
		"https://bedrock-runtime.eu-west-2.amazonaws.com/model/m/invoke", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	SignV4(req, []byte(`{}`), "eu-west-2", "bedrock", AWSCredentials{
		AccessKeyID:     "AKID",
		SecretAccessKey: "secret",
		SessionToken:    "session",
	}, time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))

	if got := req.Header.Get("X-Amz-Security-Token"); got != "session" {
		t.Fatalf("x-amz-security-token = %q", got)
	}
	if got := req.Header.Get("Authorization"); !contains(got, "x-amz-security-token") {
		t.Errorf("session token must be a signed header: %q", got)
	}
	if got := req.Header.Get("Authorization"); !contains(got, "eu-west-2") {
		t.Errorf("scope must name the region: %q", got)
	}
}

func contains(haystack, needle string) bool {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return true
		}
	}
	return false
}
