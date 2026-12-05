// Package jina implements OmniRoute's Jina Foundation passthrough for
// POST /v1/classify and POST /v1/segment.
//
// Both endpoints reuse the jina-ai connection's credential (or
// JINA_AI_API_KEY when no connection exists) and forward the caller's JSON to
// Jina unchanged: classify on api.jina.ai, segment on its own host.
package jina

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	// ProviderID is OmniRoute's Jina Foundation provider id.
	ProviderID = "jina-ai"

	// EnvAPIKey is the fallback credential OmniRoute reads when no dashboard
	// connection exists.
	EnvAPIKey = "JINA_AI_API_KEY"

	// MaxResponseBytes bounds the forwarded answer.
	MaxResponseBytes = 4 << 20
)

// FoundationBaseURL and SegmentURL are the fixed hosts OmniRoute posts to; a
// connection's base URL never redirects them. Tests reassign them to a stub.
var (
	FoundationBaseURL = "https://api.jina.ai"
	SegmentURL        = "https://segment.jina.ai/"
)

// RequestError is a caller-facing validation or credential failure.
type RequestError struct {
	Status  int
	Message string
}

func (e *RequestError) Error() string { return e.Message }

// UpstreamError carries Jina's status and message through unchanged.
type UpstreamError struct {
	StatusCode int
	Message    string
}

func (e *UpstreamError) Error() string { return e.Message }

var httpClient = &http.Client{Timeout: 120 * time.Second}

// Post forwards one JSON body to Jina with the connection's bearer token and
// returns Jina's JSON answer. A non-JSON success body becomes {"error": ...},
// exactly as OmniRoute's proxy does.
func Post(ctx context.Context, url, credential string, body []byte) (json.RawMessage, error) {
	if strings.TrimSpace(credential) == "" {
		return nil, &RequestError{
			Status:  http.StatusBadRequest,
			Message: "No credentials for provider: " + ProviderID,
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("jina request failed: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+credential)

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("jina request failed: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("jina request failed: %w", err)
	}
	if len(raw) > MaxResponseBytes {
		return nil, fmt.Errorf("jina request failed: response exceeded %d bytes", MaxResponseBytes)
	}

	var parsed json.RawMessage
	if json.Unmarshal(raw, &parsed) != nil || len(parsed) == 0 || string(parsed) == "null" {
		parsed, _ = json.Marshal(map[string]string{"error": truncate(string(raw), 500)})
	}

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &UpstreamError{StatusCode: resp.StatusCode, Message: upstreamMessage(parsed)}
	}
	return parsed, nil
}

// upstreamMessage extracts Jina's error message: a top-level message, then an
// error object/string, then the raw body.
func upstreamMessage(parsed json.RawMessage) string {
	var envelope struct {
		Message string          `json:"message"`
		Error   json.RawMessage `json:"error"`
	}
	if json.Unmarshal(parsed, &envelope) == nil {
		if strings.TrimSpace(envelope.Message) != "" {
			return envelope.Message
		}
		if len(envelope.Error) > 0 {
			var text string
			if json.Unmarshal(envelope.Error, &text) == nil && text != "" {
				return text
			}
			var object struct {
				Message string `json:"message"`
			}
			if json.Unmarshal(envelope.Error, &object) == nil && object.Message != "" {
				return object.Message
			}
		}
	}
	if len(parsed) == 0 {
		return "Provider returned an empty answer"
	}
	return truncate(string(parsed), 500)
}

func truncate(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	return value[:limit]
}
