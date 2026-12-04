// Package media implements OmniRoute's image and video generation wire
// protocols. Registry metadata (endpoint, auth header, format) comes from the
// provider catalog; each format has one generic executor so providers sharing a
// protocol do not need per-provider code.
package media

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"time"
)

// UpstreamError carries a provider's non-2xx reply verbatim.
type UpstreamError struct {
	StatusCode int
	Body       []byte
	Provider   string
}

func (e *UpstreamError) Error() string {
	return fmt.Sprintf("media provider %s returned HTTP %d", e.Provider, e.StatusCode)
}

// ImageSpec is the catalog subset needed to call an image endpoint.
type ImageSpec struct {
	ProviderID string
	BaseURL    string
	StatusURL  string
	ProURL     string
	Format     string
	AuthHeader string
}

// VideoSpec is the catalog subset needed to call a video endpoint.
type VideoSpec struct {
	ProviderID string
	BaseURL    string
	StatusURL  string
	Format     string
	AuthHeader string
}

type ImageRequest struct {
	Model          string
	Prompt         string
	Size           string
	AspectRatio    string
	N              int
	ResponseFormat string
	ImageURL       string
}

type ImageData struct {
	URL           string `json:"url,omitempty"`
	B64JSON       string `json:"b64_json,omitempty"`
	RevisedPrompt string `json:"revised_prompt,omitempty"`
}

type ImageResult struct {
	Created int64       `json:"created"`
	Data    []ImageData `json:"data"`
}

type VideoRequest struct {
	Model       string
	Prompt      string
	ImageURL    string
	AspectRatio string
	Resolution  string
	Duration    float64
}

type VideoData struct {
	URL     string `json:"url,omitempty"`
	B64JSON string `json:"b64_json,omitempty"`
	Format  string `json:"format,omitempty"`
}

type VideoResult struct {
	Created int64       `json:"created"`
	Data    []VideoData `json:"data"`
}

var httpClient = &http.Client{Timeout: 0}

func setAuth(req *http.Request, header, credential string) {
	if credential == "" || strings.EqualFold(header, "none") {
		return
	}
	switch strings.ToLower(strings.TrimSpace(header)) {
	case "", "bearer", "authorization":
		req.Header.Set("Authorization", "Bearer "+credential)
	case "key":
		req.Header.Set("Authorization", "Key "+credential)
	case "none":
	default:
		req.Header.Set(header, credential)
	}
}

// doJSON posts (or gets) a JSON payload and returns status + raw body.
func doJSON(ctx context.Context, method, url string, specHeader, credential string, body interface{}, extra map[string]string) (int, []byte, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	setAuth(req, specHeader, credential)
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
	return resp.StatusCode, raw, nil
}

func relay(provider string, status int, raw []byte) error {
	if status >= 200 && status < 300 {
		return nil
	}
	return &UpstreamError{StatusCode: status, Body: raw, Provider: provider}
}

func decodeJSON(raw []byte) map[string]interface{} {
	var m map[string]interface{}
	_ = json.Unmarshal(raw, &m)
	return m
}

// sleepCtx waits for d or returns ctx.Err().
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Poll cadence, matching OmniRoute's clamps; variables so tests can shorten them.
var (
	pollInterval = 2500 * time.Millisecond
	pollTimeout  = 300 * time.Second
)

// poll runs fn until it reports done, the context expires, or the poll budget
// is exhausted.
func poll(ctx context.Context, fn func() (bool, error)) error {
	deadline := time.Now().Add(pollTimeout)
	for {
		done, err := fn()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("media job polling timed out")
		}
		if err := sleepCtx(ctx, pollInterval); err != nil {
			return err
		}
	}
}

func toBase64(raw []byte) string { return base64.StdEncoding.EncodeToString(raw) }

// fetchBinary GETs an image and returns it as base64 (used by formats whose
// success response is raw image bytes or a URL that must be embedded).
func fetchBinary(ctx context.Context, url string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("image download returned HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32*1024*1024))
	if err != nil {
		return "", err
	}
	return toBase64(raw), nil
}

func bytesToMultipart(fields map[string]string) (*bytes.Buffer, string) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for k, v := range fields {
		_ = w.WriteField(k, v)
	}
	w.Close()
	return &buf, w.FormDataContentType()
}
