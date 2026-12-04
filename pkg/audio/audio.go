// Package audio implements the audio provider family (TTS / STT). Endpoints
// and auth headers come from the provider catalog, which is generated from
// OmniRoute's audio registry, so one implementation serves every
// OpenAI-compatible audio upstream.
package audio

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Spec is the subset of a catalog entry needed to call an audio endpoint.
type Spec struct {
	ProviderID string
	BaseURL    string
	AuthHeader string
	Format     string
	Credential string
}

// Response is the upstream reply, streamed back to the caller untouched.
type Response struct {
	Body        io.ReadCloser
	ContentType string
	StatusCode  int
}

// SupportedAuthHeader reports whether the adapter can attach this credential.
func SupportedAuthHeader(header string) bool {
	switch strings.ToLower(header) {
	case "", "bearer", "authorization", "x-api-key", "token", "x-goog-api-key",
		"xi-api-key", "x-gladia-key", "basic", "api-key", "key", "none":
		return true
	}
	return false
}

func applyAuth(req *http.Request, spec Spec, credential string) error {
	if credential == "" || strings.EqualFold(spec.AuthHeader, "none") {
		return nil
	}
	switch strings.ToLower(spec.AuthHeader) {
	case "", "bearer", "authorization":
		req.Header.Set("Authorization", "Bearer "+credential)
	case "basic":
		req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(credential)))
	case "token":
		req.Header.Set("Authorization", "Token "+credential)
	case "none":
		// explicit no-auth
	default:
		req.Header.Set(spec.AuthHeader, credential)
	}
	return nil
}

// Do forwards an audio request to the provider's declared endpoint. The body is
// passed through unchanged (JSON for speech, multipart for transcriptions), so
// the caller sees the upstream's real response or real error.
func Do(ctx context.Context, spec Spec, credential, method, contentType string, body io.Reader) (*Response, error) {
	if spec.BaseURL == "" {
		return nil, fmt.Errorf("provider %s has no audio endpoint", spec.ProviderID)
	}
	if !SupportedAuthHeader(spec.AuthHeader) {
		return nil, fmt.Errorf("provider %s requires %q authentication, which GoRoute does not implement", spec.ProviderID, spec.AuthHeader)
	}
	if method == "" {
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, spec.BaseURL, body)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("Accept", "audio/*, application/json")
	if err := applyAuth(req, spec, credential); err != nil {
		return nil, err
	}

	client := &http.Client{Timeout: 300 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	return &Response{
		Body:        resp.Body,
		ContentType: resp.Header.Get("Content-Type"),
		StatusCode:  resp.StatusCode,
	}, nil
}
