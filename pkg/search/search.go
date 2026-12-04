// Package search implements the registry-driven web-search family. Each
// provider is called through its own documented endpoint and the reply is
// normalized into the common /v1/search result shape. Upstream failures are
// returned verbatim (status + body) so callers see real errors.
package search

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Spec is the catalog subset needed to query a search provider.
type Spec struct {
	ProviderID string
	BaseURL    string
	AuthHeader string
}

type Request struct {
	Query      string
	MaxResults int
	SearchType string // web | news
}

type Result struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Snippet string `json:"snippet"`
	Content string `json:"content,omitempty"`
}

type Response struct {
	Query    string   `json:"query"`
	Provider string   `json:"provider"`
	Results  []Result `json:"results"`
	Total    int      `json:"total"`
}

// UpstreamError carries a non-2xx provider reply so the HTTP layer can relay
// the provider's own status and error body.
type UpstreamError struct {
	StatusCode int
	Body       []byte
	Provider   string
}

func (e *UpstreamError) Error() string {
	return fmt.Sprintf("search provider %s returned HTTP %d", e.Provider, e.StatusCode)
}

func applyAuth(req *http.Request, spec Spec, credential string) {
	if credential == "" || strings.EqualFold(spec.AuthHeader, "none") {
		return
	}
	switch strings.ToLower(spec.AuthHeader) {
	case "", "bearer", "authorization":
		req.Header.Set("Authorization", "Bearer "+credential)
	case "none":
	case "key":
		q := req.URL.Query()
		q.Set("key", credential)
		req.URL.RawQuery = q.Encode()
	default:
		req.Header.Set(spec.AuthHeader, credential)
	}
}

// Do performs the provider-specific search call.
func Do(ctx context.Context, spec Spec, credential string, req Request) (*Response, error) {
	if req.MaxResults <= 0 {
		req.MaxResults = 5
	}
	if req.SearchType == "" {
		req.SearchType = "web"
	}

	method, endpoint, body, contentType, err := buildRequest(spec, req)
	if err != nil {
		return nil, err
	}

	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(raw)
	}
	httpReq, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		httpReq.Header.Set("Content-Type", contentType)
	}
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("User-Agent", "GoRoute/1.0")
	applyAuth(httpReq, spec, credential)

	client := &http.Client{Timeout: 25 * time.Second}
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &UpstreamError{StatusCode: resp.StatusCode, Body: raw, Provider: spec.ProviderID}
	}

	results := normalize(raw)
	if len(results) > req.MaxResults {
		results = results[:req.MaxResults]
	}
	return &Response{
		Query: req.Query, Provider: spec.ProviderID,
		Results: results, Total: len(results),
	}, nil
}

// buildRequest maps the shared query shape onto each provider's wire format.
func buildRequest(spec Spec, req Request) (method, endpoint string, body map[string]interface{}, contentType string, err error) {
	base := strings.TrimSuffix(spec.BaseURL, "/")
	q := url.Values{}
	q.Set("q", req.Query)

	switch spec.ProviderID {
	case "brave-search":
		if req.SearchType == "news" {
			endpoint = base + "/news/search?" + q.Encode()
		} else {
			endpoint = base + "/web/search?" + q.Encode()
		}
		q.Set("count", strconv.Itoa(req.MaxResults))
		endpoint = strings.Split(endpoint, "?")[0] + "?" + q.Encode()
		return http.MethodGet, endpoint, nil, "", nil

	case "serper-search":
		return http.MethodPost, base + "/search", map[string]interface{}{
			"q": req.Query, "num": req.MaxResults,
		}, "application/json", nil

	case "tavily-search":
		return http.MethodPost, base, map[string]interface{}{
			"query": req.Query, "max_results": req.MaxResults,
			"search_depth": "basic",
		}, "application/json", nil

	case "exa-search":
		return http.MethodPost, base, map[string]interface{}{
			"query": req.Query, "numResults": req.MaxResults,
		}, "application/json", nil

	case "perplexity-search":
		return http.MethodPost, base, map[string]interface{}{
			"query": req.Query, "max_results": req.MaxResults,
		}, "application/json", nil

	case "firecrawl":
		return http.MethodPost, base, map[string]interface{}{
			"query": req.Query, "limit": req.MaxResults,
		}, "application/json", nil

	case "jina-search":
		return http.MethodGet, base + "/" + url.PathEscape(req.Query), nil, "", nil

	case "searxng-search":
		q.Set("format", "json")
		return http.MethodGet, base + "?" + q.Encode(), nil, "", nil

	case "google-pse-search":
		q.Set("num", strconv.Itoa(req.MaxResults))
		return http.MethodGet, base + "?" + q.Encode(), nil, "", nil

	case "searchapi-search":
		q.Set("q", req.Query)
		q.Set("engine", "google")
		return http.MethodGet, base + "?" + q.Encode(), nil, "", nil

	case "kimi-search":
		return http.MethodPost, base, map[string]interface{}{
			"query": req.Query, "limit": req.MaxResults,
		}, "application/json", nil
	}

	// Generic JSON search provider (nimble, linkup, parallel, anysearch,
	// keepenable, youcom, xquik, x-search, ...). Both `query` and `q` are
	// sent so either convention is satisfied.
	return http.MethodPost, base, map[string]interface{}{
		"query": req.Query, "q": req.Query, "max_results": req.MaxResults,
	}, "application/json", nil
}

// normalize extracts result items from the common provider envelopes.
func normalize(raw []byte) []Result {
	var data interface{}
	if err := json.Unmarshal(raw, &data); err != nil {
		return []Result{}
	}
	items := findItems(data, 0)
	out := make([]Result, 0, len(items))
	for _, item := range items {
		r := toResult(item)
		if r.URL != "" || r.Title != "" {
			out = append(out, r)
		}
	}
	return out
}

func findItems(node interface{}, depth int) []interface{} {
	if depth > 4 {
		return nil
	}
	switch v := node.(type) {
	case []interface{}:
		return v
	case map[string]interface{}:
		for _, key := range []string{"results", "web", "organic", "organic_results",
			"data", "items", "search_result", "documents", "hits"} {
			child, ok := v[key]
			if !ok {
				continue
			}
			if key == "web" {
				if m, ok := child.(map[string]interface{}); ok {
					if items := findItems(m["results"], depth+1); len(items) > 0 {
						return items
					}
					continue
				}
			}
			if items := findItems(child, depth+1); len(items) > 0 {
				return items
			}
		}
	}
	return nil
}

func toResult(node interface{}) Result {
	m, ok := node.(map[string]interface{})
	if !ok {
		return Result{}
	}
	str := func(keys ...string) string {
		for _, key := range keys {
			if s, ok := m[key].(string); ok && s != "" {
				return s
			}
		}
		return ""
	}
	r := Result{
		Title:   str("title", "name", "heading"),
		URL:     str("url", "link", "href", "source_url"),
		Snippet: str("snippet", "description", "summary", "text", "content", "body"),
		Content: str("content", "markdown", "raw_content"),
	}
	return r
}
