// Package upstream holds the HTTP plumbing shared by the provider families that
// speak a JSON request/response protocol: moderation, embeddings and rerank.
package upstream

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const maxResponseBytes = 32 << 20

// AWSCredentials is a long-lived AWS identity for SigV4 request signing.
type AWSCredentials struct {
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
}

// ParseAWSCredentials splits a stored Bedrock credential into either SigV4
// credentials (a JSON object with access_key_id/secret_access_key, optionally a
// session token and region) or false when the value is a plain API key, which
// the Bedrock registry declares as a bearer token.
func ParseAWSCredentials(credential string) (AWSCredentials, string, bool) {
	trimmed := strings.TrimSpace(credential)
	if !strings.HasPrefix(trimmed, "{") {
		return AWSCredentials{}, "", false
	}
	var parsed struct {
		AccessKeyID     string `json:"access_key_id"`
		AccessKeyIDAlt  string `json:"accessKeyId"`
		SecretAccessKey string `json:"secret_access_key"`
		SecretKeyAlt    string `json:"secretAccessKey"`
		SessionToken    string `json:"session_token"`
		SessionTokenAlt string `json:"sessionToken"`
		Region          string `json:"region"`
	}
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
		return AWSCredentials{}, "", false
	}
	accessKey := parsed.AccessKeyID
	if accessKey == "" {
		accessKey = parsed.AccessKeyIDAlt
	}
	secret := parsed.SecretAccessKey
	if secret == "" {
		secret = parsed.SecretKeyAlt
	}
	if accessKey == "" || secret == "" {
		return AWSCredentials{}, "", false
	}
	session := parsed.SessionToken
	if session == "" {
		session = parsed.SessionTokenAlt
	}
	return AWSCredentials{
		AccessKeyID:     accessKey,
		SecretAccessKey: secret,
		SessionToken:    session,
	}, parsed.Region, true
}

// Response is an upstream reply with the body buffered so the caller can relay
// the provider's own status and payload untouched.
type Response struct {
	StatusCode  int
	ContentType string
	Body        []byte
}

// SupportedAuthHeader reports whether ApplyAuth can attach this credential.
func SupportedAuthHeader(header string) bool {
	switch strings.ToLower(strings.TrimSpace(header)) {
	case "", "bearer", "authorization", "x-api-key", "api-key", "token", "key",
		"x-goog-api-key", "basic", "none":
		return true
	}
	return false
}

// ApplyAuth attaches the credential using the header shape the provider declares.
func ApplyAuth(req *http.Request, authHeader, credential string) {
	if credential == "" || strings.EqualFold(authHeader, "none") {
		return
	}
	switch strings.ToLower(strings.TrimSpace(authHeader)) {
	case "", "bearer", "authorization":
		req.Header.Set("Authorization", "Bearer "+credential)
	case "token":
		req.Header.Set("Authorization", "Token "+credential)
	case "key":
		req.Header.Set("Authorization", "Key "+credential)
	case "basic":
		req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(credential)))
	case "api-key":
		req.Header.Set("api-key", credential)
	case "x-api-key":
		req.Header.Set("x-api-key", credential)
	case "x-goog-api-key":
		req.Header.Set("x-goog-api-key", credential)
	default:
		req.Header.Set(authHeader, credential)
	}
}

// PostJSON sends a JSON body and buffers the reply, including error statuses, so
// the caller can relay the provider's own response instead of inventing one.
func PostJSON(ctx context.Context, url, authHeader, credential string, payload []byte) (*Response, error) {
	req, err := NewJSONRequest(ctx, url, nil, payload)
	if err != nil {
		return nil, err
	}
	ApplyAuth(req, authHeader, credential)
	return Execute(req)
}

// NewJSONRequest builds a JSON POST. headers are applied on top of the defaults
// so a family whose wire protocol needs identity headers can add them without
// forking the transport; a nil map is fine.
func NewJSONRequest(ctx context.Context, url string, headers map[string]string, payload []byte) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	return req, nil
}

// Execute sends a prepared request and buffers the reply, including error
// statuses, so the caller can relay the provider's own response.
func Execute(req *http.Request) (*Response, error) {
	client := &http.Client{Timeout: 120 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("read upstream response: %w", err)
	}
	return &Response{
		StatusCode:  resp.StatusCode,
		ContentType: resp.Header.Get("Content-Type"),
		Body:        body,
	}, nil
}
