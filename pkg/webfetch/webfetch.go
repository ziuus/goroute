// Package webfetch executes the URL-to-markdown fetch providers that
// OmniRoute exposes on /v1/web/fetch. Those providers have no chat surface at
// all: their only wire is a fetch request that returns page content, so they
// are catalog rows of their own family rather than chat providers.
package webfetch

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Request is one normalized fetch request.
type Request struct {
	URL             string
	Format          string // "markdown", "text", "html", "links"
	IncludeMetadata bool
}

// Metadata carries the page-level fields a fetch provider may report.
type Metadata struct {
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
}

// Response is the normalized result returned on /v1/web/fetch.
type Response struct {
	Provider      string    `json:"provider"`
	URL           string    `json:"url"`
	Content       string    `json:"content"`
	Links         []string  `json:"links"`
	Metadata      *Metadata `json:"metadata"`
	ScreenshotURL *string   `json:"screenshot_url"`
}

// Spec names the configured provider and the credential material for it.
type Spec struct {
	ProviderID string
	BaseURL    string
	Credential string
	// AuthHeader is the catalog header the credential is sent in. Empty means
	// the adapter's own default header.
	AuthHeader string
}

// UpstreamError carries the provider's HTTP status so the route can mirror it.
type UpstreamError struct {
	StatusCode int
	Message    string
}

func (e *UpstreamError) Error() string { return e.Message }

// Fetch runs one provider. Every provider here is synchronous HTTP; a caller
// that names an unknown provider gets a precise error instead of a silent
// fallback to the generic HTML fetcher.
func Fetch(ctx context.Context, spec Spec, req Request) (*Response, error) {
	if strings.TrimSpace(req.URL) == "" {
		return nil, fmt.Errorf("url parameter is required")
	}
	parsed, err := url.Parse(req.URL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, fmt.Errorf("invalid http/https url: %s", req.URL)
	}
	base := strings.TrimSuffix(spec.BaseURL, "/")
	if base == "" {
		return nil, fmt.Errorf("web-fetch provider %s has no endpoint; configure its base_url", spec.ProviderID)
	}

	client := &http.Client{Timeout: 60 * time.Second}
	switch spec.ProviderID {
	case "jina-reader":
		return jinaFetch(ctx, client, base, spec.Credential, req)
	case "tinyfish":
		return tinyfishFetch(ctx, client, base, spec.Credential, req)
	default:
		return nil, fmt.Errorf("no web-fetch adapter for provider %s", spec.ProviderID)
	}
}

// escapeTarget percent-encodes the whole target URL, the encoding the Jina
// Reader path expects (encodeURIComponent semantics, no "+" for spaces).
func escapeTarget(target string) string {
	return strings.ReplaceAll(url.QueryEscape(target), "+", "%20")
}

func returnFormat(req Request) string {
	switch req.Format {
	case "text", "html", "markdown", "links":
		return req.Format
	default:
		return "markdown"
	}
}

func jinaFetch(ctx context.Context, client *http.Client, base, credential string, req Request) (*Response, error) {
	endpoint := base + "/" + escapeTarget(req.URL)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("X-Return-Format", returnFormat(req))
	if req.Format == "links" {
		httpReq.Header.Set("X-With-Links-Summary", "true")
	}
	if credential != "" {
		httpReq.Header.Set("Authorization", "Bearer "+credential)
	}

	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, &UpstreamError{StatusCode: http.StatusBadGateway, Message: "Jina Reader request failed: " + err.Error()}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
	if resp.StatusCode != http.StatusOK {
		return nil, &UpstreamError{
			StatusCode: resp.StatusCode,
			Message:    fmt.Sprintf("Jina Reader error %d: %s", resp.StatusCode, strings.TrimSpace(string(body))),
		}
	}

	result := &Response{Provider: "jina-reader", URL: req.URL, Links: []string{}}
	if strings.Contains(resp.Header.Get("Content-Type"), "json") {
		var payload struct {
			Data struct {
				Content     string   `json:"content"`
				Text        string   `json:"text"`
				Title       string   `json:"title"`
				Description string   `json:"description"`
				Links       []string `json:"links"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			return nil, &UpstreamError{StatusCode: http.StatusBadGateway, Message: "unreadable Jina Reader response: " + err.Error()}
		}
		result.Content = payload.Data.Content
		if result.Content == "" {
			result.Content = payload.Data.Text
		}
		if req.IncludeMetadata {
			result.Metadata = &Metadata{Title: payload.Data.Title, Description: payload.Data.Description}
		}
		if req.Format == "links" {
			result.Links = append(result.Links, payload.Data.Links...)
		}
	} else {
		result.Content = string(body)
	}
	return result, nil
}

func tinyfishFetch(ctx context.Context, client *http.Client, base, credential string, req Request) (*Response, error) {
	if credential == "" {
		return nil, &UpstreamError{StatusCode: http.StatusUnauthorized, Message: "TinyFish API key required"}
	}
	payload, _ := json.Marshal(map[string]interface{}{
		"urls":   []string{req.URL},
		"format": returnFormat(req),
		"ttl":    0,
	})
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, base, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-API-Key", credential)

	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, &UpstreamError{StatusCode: http.StatusBadGateway, Message: "TinyFish request failed: " + err.Error()}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
	if resp.StatusCode != http.StatusOK {
		return nil, &UpstreamError{
			StatusCode: resp.StatusCode,
			Message:    fmt.Sprintf("TinyFish error %d: %s", resp.StatusCode, strings.TrimSpace(string(body))),
		}
	}

	var parsed struct {
		Results []struct {
			Text        string `json:"text"`
			Title       string `json:"title"`
			Description string `json:"description"`
		} `json:"results"`
		Errors []struct {
			Message string `json:"message"`
			Error   string `json:"error"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, &UpstreamError{StatusCode: http.StatusBadGateway, Message: "unreadable TinyFish response: " + err.Error()}
	}
	if len(parsed.Results) == 0 {
		message := "TinyFish could not fetch the requested URL"
		if len(parsed.Errors) > 0 {
			if parsed.Errors[0].Message != "" {
				message = parsed.Errors[0].Message
			} else if parsed.Errors[0].Error != "" {
				message = parsed.Errors[0].Error
			}
		}
		return nil, &UpstreamError{StatusCode: http.StatusBadGateway, Message: message}
	}
	result := &Response{
		Provider: "tinyfish",
		URL:      req.URL,
		Content:  parsed.Results[0].Text,
		Links:    []string{},
	}
	if req.IncludeMetadata {
		result.Metadata = &Metadata{
			Title:       parsed.Results[0].Title,
			Description: parsed.Results[0].Description,
		}
	}
	return result, nil
}
