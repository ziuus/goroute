package media

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
)

// SYNTX's media APIs are chat-scoped: create a chat, submit a generate call,
// then read the assistant message that carries the finished media URL. GoRoute
// implements that same sequence for music and upscale.

const (
	syntxOrigin    = "https://syntx.ai"
	syntxUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/149.0.0.0 Safari/537.36"
)

// InvalidInputError marks a request GoRoute cannot build faithfully (missing
// model, missing prompt, unreadable source image). Handlers map it to 400
// rather than pretending an upstream failed.
type InvalidInputError struct{ Message string }

func (e *InvalidInputError) Error() string { return e.Message }

func invalidInput(format string, args ...interface{}) error {
	return &InvalidInputError{Message: fmt.Sprintf(format, args...)}
}

// CredentialError marks a credential a provider will certainly reject (for
// example a missing SYNTX site JWT), which handlers map to 401.
type CredentialError struct{ Message string }

func (e *CredentialError) Error() string { return e.Message }

func syntxHeaders(token string) map[string]string {
	return map[string]string{
		"Accept":          "application/json, text/plain, */*",
		"Accept-Language": "en",
		"Authorization":   "Bearer " + strings.TrimSpace(strings.TrimPrefix(token, "Bearer ")),
		"Origin":          syntxOrigin,
		"Referer":         syntxOrigin + "/",
		"User-Agent":      syntxUserAgent,
	}
}

func syntxJSON(ctx context.Context, method, url, token string, body interface{}) (int, []byte, error) {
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
	for k, v := range syntxHeaders(token) {
		req.Header.Set(k, v)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024))
	return resp.StatusCode, raw, nil
}

// syntxTarget splits "ai_name/model_type" the way OmniRoute's registry parser
// does, falling back to the family's default service.
func syntxTarget(model, fallback string) (aiName, modelType string) {
	model = strings.TrimSpace(model)
	if i := strings.Index(model, "/"); i > 0 && i < len(model)-1 {
		return model[:i], model[i+1:]
	}
	if model == "" {
		model = fallback
	}
	return model, model
}

func isSyntxJWT(token string) bool {
	raw := strings.TrimSpace(strings.TrimPrefix(token, "Bearer "))
	return strings.HasPrefix(raw, "eyJ") && len(strings.Split(raw, ".")) == 3
}

func syntxCreateChat(ctx context.Context, base, token, scope, title string) (string, error) {
	title = strings.TrimSpace(title)
	if len(title) > 60 {
		title = title[:60]
	}
	if title == "" {
		title = "media"
	}
	status, raw, err := syntxJSON(ctx, http.MethodPost, base+"/api/v1/chats", token,
		map[string]interface{}{"title": title, "scope": scope})
	if err != nil {
		return "", err
	}
	if status < 200 || status >= 300 {
		return "", &UpstreamError{StatusCode: status, Body: raw, Provider: "syntx"}
	}
	uuid, _ := decodeJSON(raw)["uuid"].(string)
	if uuid == "" {
		return "", fmt.Errorf("syntx create chat returned no uuid")
	}
	return uuid, nil
}

// syntxImmediateURLs pulls finished media URLs out of a generate response so a
// synchronous producer does not pay for a poll.
func syntxImmediateURLs(raw []byte, kind string) []string {
	var found []string
	var walk func(value interface{}, depth int)
	walk = func(value interface{}, depth int) {
		if depth > 8 {
			return
		}
		switch v := value.(type) {
		case map[string]interface{}:
			objectType, _ := v["object_type"].(string)
			objectURL, _ := v["object_url"].(string)
			if objectURL != "" && (objectType == kind || objectType == "") {
				found = appendUnique(found, objectURL)
			}
			for _, key := range []string{"url", "media_url"} {
				if s, ok := v[key].(string); ok && strings.HasPrefix(s, "http") {
					found = appendUnique(found, s)
				}
			}
			for _, nested := range v {
				walk(nested, depth+1)
			}
		case []interface{}:
			for _, nested := range v {
				walk(nested, depth+1)
			}
		case string:
			if strings.HasPrefix(v, "http") && !strings.Contains(v, "/api/") {
				found = appendUnique(found, v)
			}
		}
	}
	var parsed interface{}
	if json.Unmarshal(raw, &parsed) == nil {
		walk(parsed, 0)
	}
	return found
}

type syntxMessage struct {
	UUID          string                   `json:"uuid"`
	AuthorID      int                      `json:"author_id"`
	MessageObject []map[string]interface{} `json:"message_object"`
}

// syntxPollMedia waits for the chat's latest assistant message to report every
// object completed, then returns the URLs of the requested media kind.
func syntxPollMedia(ctx context.Context, base, token, chatUUID, kind string) ([]string, error) {
	var urls []string
	err := poll(ctx, func() (bool, error) {
		status, raw, err := syntxJSON(ctx, http.MethodGet,
			base+"/api/v1/chats/"+chatUUID+"/messages?page_size=50", token, nil)
		if err != nil {
			return false, err
		}
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			return false, &CredentialError{Message: "syntx rejected the site JWT"}
		}
		if status < 200 || status >= 300 {
			return false, &UpstreamError{StatusCode: status, Body: raw, Provider: "syntx"}
		}
		var messages []syntxMessage
		if data := decodeJSON(raw)["messages"]; data != nil {
			b, _ := json.Marshal(data)
			_ = json.Unmarshal(b, &messages)
		} else {
			_ = json.Unmarshal(raw, &messages)
		}
		var latest *syntxMessage
		for i := range messages {
			if messages[i].AuthorID == -1 {
				latest = &messages[i]
			}
		}
		if latest == nil || len(latest.MessageObject) == 0 {
			return false, nil
		}
		ready := true
		for _, object := range latest.MessageObject {
			if completed, _ := object["completed"].(bool); !completed {
				ready = false
				break
			}
		}
		if !ready {
			return false, nil
		}
		for _, object := range latest.MessageObject {
			objectType, _ := object["object_type"].(string)
			objectURL, _ := object["object_url"].(string)
			if objectURL != "" && (objectType == kind || objectType == "") {
				urls = appendUnique(urls, objectURL)
			}
		}
		return len(urls) > 0, nil
	})
	return urls, err
}

func syntxUploadFile(ctx context.Context, base, token, filename, mimeType string, data []byte) (string, error) {
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	part, err := writer.CreateFormFile("files", filename)
	if err != nil {
		return "", err
	}
	if _, err := part.Write(data); err != nil {
		return "", err
	}
	_ = writer.WriteField("destination", "uploaded")
	_ = writer.WriteField("check_duplicates", "true")
	_ = writer.WriteField("model_type", "")
	writer.Close()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/v1/chats/upload-files", &buf)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	for k, v := range syntxHeaders(token) {
		req.Header.Set(k, v)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", &UpstreamError{StatusCode: resp.StatusCode, Body: raw, Provider: "syntx"}
	}
	data2 := decodeJSON(raw)
	files, _ := data2["files"].([]interface{})
	if len(files) == 0 {
		if inner, ok := data2["data"].(map[string]interface{}); ok {
			files, _ = inner["files"].([]interface{})
		}
	}
	if len(files) > 0 {
		if first, ok := files[0].(map[string]interface{}); ok {
			if url, _ := first["url"].(string); url != "" {
				return url, nil
			}
		}
	}
	return "", fmt.Errorf("syntx rejected the upload")
}

func appendUnique(list []string, value string) []string {
	if value == "" {
		return list
	}
	for _, existing := range list {
		if existing == value {
			return list
		}
	}
	return append(list, value)
}

// syntxDesignGenerate submits an image/upscale design job and waits for it.
func syntxDesignGenerate(ctx context.Context, base, token, model, prompt, scope string, settings map[string]interface{}) ([]string, error) {
	aiName, modelType := syntxTarget(model, syntxDefaultAI(scope))
	merged := map[string]interface{}{"model_type": modelType}
	for k, v := range settings {
		merged[k] = v
	}
	chatUUID, err := syntxCreateChat(ctx, base, token, scope, prompt)
	if err != nil {
		return nil, err
	}
	status, raw, err := syntxJSON(ctx, http.MethodPost,
		base+"/api/v1/design/generate?ai_name="+aiName, token,
		map[string]interface{}{"chat_uuid": chatUUID, "prompt": prompt, "settings": merged})
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, &UpstreamError{StatusCode: status, Body: raw, Provider: "syntx"}
	}
	if urls := syntxImmediateURLs(raw, "image"); len(urls) > 0 {
		return urls, nil
	}
	return syntxPollMedia(ctx, base, token, chatUUID, "image")
}

func syntxDefaultAI(scope string) string {
	if scope == "upscale" {
		return "magnific"
	}
	return "sora-images"
}

// syntxToken normalizes a credential into the raw site JWT and rejects values
// that cannot be one, instead of letting SYNTX answer 401 later.
func syntxToken(credential string) (string, error) {
	token := strings.TrimSpace(strings.TrimPrefix(credential, "Bearer "))
	if !isSyntxJWT(token) {
		return "", &CredentialError{Message: "SYNTX needs the site Bearer JWT from syntx.ai"}
	}
	return token, nil
}
