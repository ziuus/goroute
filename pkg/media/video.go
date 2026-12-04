package media

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// DoVideo creates a video generation job and polls it to completion, following
// each provider's documented async contract from OmniRoute's executors.
func DoVideo(ctx context.Context, spec VideoSpec, credential string, req VideoRequest) (*VideoResult, error) {
	if spec.BaseURL == "" {
		return nil, fmt.Errorf("provider %s has no video endpoint", spec.ProviderID)
	}
	base := strings.TrimSuffix(spec.BaseURL, "/")
	switch spec.Format {
	case "xai-video":
		return videoXai(ctx, spec, credential, req, base)
	case "runwayml":
		return videoRunway(ctx, spec, credential, req, base)
	case "minimax-video":
		return videoMinimax(ctx, spec, credential, req, base)
	case "dashscope-video":
		return videoDashscope(ctx, spec, credential, req, base)
	case "together-video":
		return videoTogether(ctx, spec, credential, req, base)
	case "fal-ai-video":
		return videoFal(ctx, spec, credential, req, base)
	case "segmind":
		return videoSegmind(ctx, spec, credential, req, base)
	}
	return nil, fmt.Errorf("video format %q is not implemented", spec.Format)
}

func okResult(url, format string) *VideoResult {
	return &VideoResult{Created: time.Now().Unix(), Data: []VideoData{{URL: url, Format: format}}}
}

func videoXai(ctx context.Context, spec VideoSpec, cred string, req VideoRequest, base string) (*VideoResult, error) {
	body := map[string]interface{}{"model": req.Model, "prompt": req.Prompt}
	if req.ImageURL != "" {
		body["image"] = map[string]interface{}{"url": req.ImageURL}
	}
	if req.AspectRatio != "" {
		body["aspect_ratio"] = req.AspectRatio
	}
	if req.Resolution != "" {
		body["resolution"] = req.Resolution
	}
	if req.Duration > 0 {
		body["duration"] = req.Duration
	}
	status, raw, err := doJSON(ctx, http.MethodPost, base, spec.AuthHeader, cred, body, nil)
	if err != nil {
		return nil, err
	}
	if err := relay(spec.ProviderID, status, raw); err != nil {
		return nil, err
	}
	job := decodeJSON(raw)
	id, _ := job["request_id"].(string)
	if id == "" {
		if url := videoURLFrom(job); url != "" {
			return okResult(url, "mp4"), nil
		}
		return nil, fmt.Errorf("xai-video returned no request_id: %s", strings.TrimSpace(string(raw)))
	}
	var videoURL string
	err = poll(ctx, func() (bool, error) {
		st, bodyRaw, err := doJSON(ctx, http.MethodGet, base+"/"+id, spec.AuthHeader, cred, nil, nil)
		if err != nil {
			return false, err
		}
		if err := relay(spec.ProviderID, st, bodyRaw); err != nil {
			return false, err
		}
		job := decodeJSON(bodyRaw)
		switch strings.ToLower(fmt.Sprint(job["status"])) {
		case "done", "completed", "succeeded":
			videoURL = videoURLFrom(job)
			return true, nil
		case "failed", "error", "cancelled":
			return false, fmt.Errorf("xai-video job failed: %s", strings.TrimSpace(string(bodyRaw)))
		}
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	return okResult(videoURL, "mp4"), nil
}

func videoRunway(ctx context.Context, spec VideoSpec, cred string, req VideoRequest, base string) (*VideoResult, error) {
	endpoint := base + "/text_to_video"
	body := map[string]interface{}{
		"model": req.Model, "promptText": req.Prompt,
		"ratio": "1280:720", "duration": 5,
	}
	if req.ImageURL != "" {
		endpoint = base + "/image_to_video"
		body["promptImage"] = req.ImageURL
	}
	if req.AspectRatio == "720:1280" || req.AspectRatio == "9:16" {
		body["ratio"] = "720:1280"
	}
	if req.Duration > 0 {
		body["duration"] = req.Duration
	}
	status, raw, err := doJSON(ctx, http.MethodPost, endpoint, spec.AuthHeader, cred, body, map[string]string{
		"X-Runway-Version": "2024-11-06",
	})
	if err != nil {
		return nil, err
	}
	if err := relay(spec.ProviderID, status, raw); err != nil {
		return nil, err
	}
	job := decodeJSON(raw)
	id, _ := job["id"].(string)
	if id == "" {
		return nil, fmt.Errorf("runwayml returned no task id: %s", strings.TrimSpace(string(raw)))
	}
	var videoURL string
	err = poll(ctx, func() (bool, error) {
		st, bodyRaw, err := doJSON(ctx, http.MethodGet, base+"/tasks/"+id, spec.AuthHeader, cred, nil, map[string]string{
			"X-Runway-Version": "2024-11-06",
		})
		if err != nil {
			return false, err
		}
		if err := relay(spec.ProviderID, st, bodyRaw); err != nil {
			return false, err
		}
		job := decodeJSON(bodyRaw)
		switch strings.ToUpper(fmt.Sprint(job["status"])) {
		case "SUCCEEDED":
			if outputs, ok := job["output"].([]interface{}); ok && len(outputs) > 0 {
				videoURL, _ = outputs[0].(string)
			}
			return true, nil
		case "FAILED", "CANCELLED":
			return false, fmt.Errorf("runwayml task failed: %s", strings.TrimSpace(string(bodyRaw)))
		}
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	return okResult(videoURL, "mp4"), nil
}

func videoMinimax(ctx context.Context, spec VideoSpec, cred string, req VideoRequest, base string) (*VideoResult, error) {
	body := map[string]interface{}{"model": req.Model, "prompt": req.Prompt}
	if req.Duration > 0 {
		body["duration"] = int(req.Duration)
	}
	if req.Resolution != "" {
		body["resolution"] = req.Resolution
	}
	if req.ImageURL != "" {
		body["first_frame_image"] = req.ImageURL
	}
	status, raw, err := doJSON(ctx, http.MethodPost, base, spec.AuthHeader, cred, body, nil)
	if err != nil {
		return nil, err
	}
	if err := relay(spec.ProviderID, status, raw); err != nil {
		return nil, err
	}
	if msg := baseRespError(raw); msg != "" {
		return nil, &UpstreamError{StatusCode: 502, Body: []byte(msg), Provider: spec.ProviderID}
	}
	job := decodeJSON(raw)
	taskID, _ := job["task_id"].(string)
	if taskID == "" {
		return nil, fmt.Errorf("minimax-video returned no task_id: %s", strings.TrimSpace(string(raw)))
	}
	statusURL := spec.StatusURL
	if statusURL == "" {
		statusURL = base + "/query"
	}
	var fileID string
	var directURL string
	err = poll(ctx, func() (bool, error) {
		st, bodyRaw, err := doJSON(ctx, http.MethodGet, statusURL+"?task_id="+taskID, spec.AuthHeader, cred, nil, nil)
		if err != nil {
			return false, err
		}
		if err := relay(spec.ProviderID, st, bodyRaw); err != nil {
			return false, err
		}
		job := decodeJSON(bodyRaw)
		switch strings.ToLower(fmt.Sprint(job["status"])) {
		case "success":
			fileID, _ = job["file_id"].(string)
			return true, nil
		case "fail", "failed":
			return false, fmt.Errorf("minimax-video task failed: %s", strings.TrimSpace(string(bodyRaw)))
		}
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	if fileID != "" {
		filesURL := minimaxFilesURL(spec.StatusURL)
		st, bodyRaw, err := doJSON(ctx, http.MethodGet, filesURL+"?file_id="+fileID, spec.AuthHeader, cred, nil, nil)
		if err != nil {
			return nil, err
		}
		if err := relay(spec.ProviderID, st, bodyRaw); err != nil {
			return nil, err
		}
		file := decodeJSON(bodyRaw)
		if f, ok := file["file"].(map[string]interface{}); ok {
			directURL, _ = f["download_url"].(string)
		}
	}
	if directURL == "" {
		return nil, fmt.Errorf("minimax-video produced no download URL")
	}
	return okResult(directURL, "mp4"), nil
}

func minimaxFilesURL(statusURL string) string {
	if strings.Contains(statusURL, "/query/video_generation") {
		return strings.Replace(statusURL, "/query/video_generation", "/files/retrieve", 1)
	}
	if i := strings.LastIndex(statusURL, "/v1/"); i >= 0 {
		return statusURL[:i] + "/v1/files/retrieve"
	}
	return "https://api.minimax.io/v1/files/retrieve"
}

func videoDashscope(ctx context.Context, spec VideoSpec, cred string, req VideoRequest, base string) (*VideoResult, error) {
	body := map[string]interface{}{
		"model":      req.Model,
		"input":      map[string]interface{}{"prompt": req.Prompt},
		"parameters": map[string]interface{}{},
	}
	if req.ImageURL != "" {
		body["input"] = map[string]interface{}{"prompt": req.Prompt, "img_url": req.ImageURL}
	}
	status, raw, err := doJSON(ctx, http.MethodPost, base+"/services/aigc/video-generation/video-synthesis",
		spec.AuthHeader, cred, body, map[string]string{"X-DashScope-Async": "enable"})
	if err != nil {
		return nil, err
	}
	if err := relay(spec.ProviderID, status, raw); err != nil {
		return nil, err
	}
	job := decodeJSON(raw)
	output, _ := job["output"].(map[string]interface{})
	taskID, _ := output["task_id"].(string)
	if taskID == "" {
		return nil, fmt.Errorf("dashscope-video returned no task_id: %s", strings.TrimSpace(string(raw)))
	}
	statusURL := spec.StatusURL
	if statusURL == "" {
		statusURL = base + "/tasks"
	}
	var videoURL string
	err = poll(ctx, func() (bool, error) {
		st, bodyRaw, err := doJSON(ctx, http.MethodGet, statusURL+"/"+taskID, spec.AuthHeader, cred, nil, nil)
		if err != nil {
			return false, err
		}
		if err := relay(spec.ProviderID, st, bodyRaw); err != nil {
			return false, err
		}
		job := decodeJSON(bodyRaw)
		out, _ := job["output"].(map[string]interface{})
		switch strings.ToUpper(fmt.Sprint(out["task_status"])) {
		case "SUCCEEDED":
			videoURL, _ = out["video_url"].(string)
			return true, nil
		case "FAILED", "CANCELED":
			return false, fmt.Errorf("dashscope-video task failed: %s", strings.TrimSpace(string(bodyRaw)))
		}
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	return okResult(videoURL, "mp4"), nil
}

func videoTogether(ctx context.Context, spec VideoSpec, cred string, req VideoRequest, base string) (*VideoResult, error) {
	body := map[string]interface{}{"model": req.Model, "prompt": req.Prompt}
	if req.Duration > 0 {
		body["seconds"] = req.Duration
	}
	status, raw, err := doJSON(ctx, http.MethodPost, base, spec.AuthHeader, cred, body, nil)
	if err != nil {
		return nil, err
	}
	if err := relay(spec.ProviderID, status, raw); err != nil {
		return nil, err
	}
	job := decodeJSON(raw)
	id, _ := job["id"].(string)
	if id == "" {
		id, _ = job["request_id"].(string)
	}
	if id == "" {
		if url := videoURLFrom(job); url != "" {
			return okResult(url, "mp4"), nil
		}
		return nil, fmt.Errorf("together-video returned no job id: %s", strings.TrimSpace(string(raw)))
	}
	var videoURL string
	err = poll(ctx, func() (bool, error) {
		st, bodyRaw, err := doJSON(ctx, http.MethodGet, base+"/"+id, spec.AuthHeader, cred, nil, nil)
		if err != nil {
			return false, err
		}
		if err := relay(spec.ProviderID, st, bodyRaw); err != nil {
			return false, err
		}
		job := decodeJSON(bodyRaw)
		switch strings.ToLower(fmt.Sprint(job["status"])) {
		case "completed", "succeeded", "success":
			videoURL = videoURLFrom(job)
			return true, nil
		case "failed", "error", "cancelled":
			return false, fmt.Errorf("together-video job failed: %s", strings.TrimSpace(string(bodyRaw)))
		}
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	return okResult(videoURL, "mp4"), nil
}

func videoFal(ctx context.Context, spec VideoSpec, cred string, req VideoRequest, base string) (*VideoResult, error) {
	endpoint := base + "/" + strings.TrimPrefix(req.Model, "/")
	status, raw, err := doJSON(ctx, http.MethodPost, endpoint, spec.AuthHeader, cred,
		map[string]interface{}{"prompt": req.Prompt}, nil)
	if err != nil {
		return nil, err
	}
	if err := relay(spec.ProviderID, status, raw); err != nil {
		return nil, err
	}
	job := decodeJSON(raw)
	statusURL, _ := job["status_url"].(string)
	responseURL, _ := job["response_url"].(string)
	if statusURL == "" {
		if url := videoURLFrom(job); url != "" {
			return okResult(url, "mp4"), nil
		}
		return nil, fmt.Errorf("fal-ai-video returned no status_url: %s", strings.TrimSpace(string(raw)))
	}
	err = poll(ctx, func() (bool, error) {
		st, bodyRaw, err := doJSON(ctx, http.MethodGet, statusURL, spec.AuthHeader, cred, nil, nil)
		if err != nil {
			return false, err
		}
		if err := relay(spec.ProviderID, st, bodyRaw); err != nil {
			return false, err
		}
		job := decodeJSON(bodyRaw)
		switch strings.ToUpper(fmt.Sprint(job["status"])) {
		case "COMPLETED":
			return true, nil
		case "FAILED", "CANCELLED":
			return false, fmt.Errorf("fal-ai-video job failed: %s", strings.TrimSpace(string(bodyRaw)))
		}
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	if responseURL == "" {
		return nil, fmt.Errorf("fal-ai-video returned no response_url")
	}
	st, bodyRaw, err := doJSON(ctx, http.MethodGet, responseURL, spec.AuthHeader, cred, nil, nil)
	if err != nil {
		return nil, err
	}
	if err := relay(spec.ProviderID, st, bodyRaw); err != nil {
		return nil, err
	}
	return okResult(videoURLFrom(decodeJSON(bodyRaw)), "mp4"), nil
}

// videoSegmind mirrors OmniRoute's Segmind video provider: POST {base}/{model}
// with x-api-key auth, answered with raw video bytes.
func videoSegmind(ctx context.Context, spec VideoSpec, cred string, req VideoRequest, base string) (*VideoResult, error) {
	endpoint := base + "/" + strings.TrimPrefix(req.Model, "/")
	body := map[string]interface{}{"prompt": req.Prompt}
	if req.AspectRatio != "" {
		body["aspect_ratio"] = req.AspectRatio
	}
	if req.Duration > 0 {
		body["duration"] = req.Duration
	}
	status, raw, err := doJSON(ctx, http.MethodPost, endpoint, spec.AuthHeader, cred, body, nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, &UpstreamError{StatusCode: status, Body: raw, Provider: spec.ProviderID}
	}
	return &VideoResult{Created: time.Now().Unix(), Data: []VideoData{{B64JSON: toBase64(raw), Format: "mp4"}}}, nil
}

// videoURLFrom pulls a result URL out of the common job envelopes.
func videoURLFrom(job map[string]interface{}) string {
	if v, ok := job["video"].(map[string]interface{}); ok {
		if url, ok := v["url"].(string); ok {
			return url
		}
	}
	if v, ok := job["output"].(map[string]interface{}); ok {
		if url, ok := v["url"].(string); ok {
			return url
		}
		if url, ok := v["video_url"].(string); ok {
			return url
		}
	}
	for _, key := range []string{"url", "video_url", "output_url", "download_url"} {
		if s, ok := job[key].(string); ok && strings.HasPrefix(s, "http") {
			return s
		}
	}
	for _, key := range []string{"outputs", "output", "data", "videos"} {
		if list, ok := job[key].([]interface{}); ok && len(list) > 0 {
			switch first := list[0].(type) {
			case string:
				if strings.HasPrefix(first, "http") {
					return first
				}
			case map[string]interface{}:
				if s, ok := first["url"].(string); ok {
					return s
				}
			}
		}
	}
	return ""
}

// baseRespError surfaces MiniMax's application-level errors (HTTP 200 with a
// non-zero base_resp.status_code).
func baseRespError(raw []byte) string {
	job := decodeJSON(raw)
	resp, ok := job["base_resp"].(map[string]interface{})
	if !ok {
		return ""
	}
	code, _ := resp["status_code"].(float64)
	if code == 0 {
		return ""
	}
	msg, _ := resp["status_msg"].(string)
	if msg == "" {
		msg = "MiniMax application error"
	}
	return msg
}
