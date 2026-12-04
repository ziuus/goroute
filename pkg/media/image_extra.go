package media

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// imageSegmind mirrors OmniRoute's Segmind provider: POST {base}/{model} with
// an x-api-key and a JSON body, answered with raw image bytes.
func imageSegmind(ctx context.Context, spec ImageSpec, cred string, req ImageRequest, base string) (*ImageResult, error) {
	endpoint := base + "/" + strings.TrimPrefix(req.Model, "/")
	width, height := splitSize(req.Size)
	if width == 0 {
		width, height = 1024, 1024
	}
	n := req.N
	if n <= 0 {
		n = 1
	}
	body := map[string]interface{}{"prompt": req.Prompt, "width": width, "height": height, "samples": n}
	raw, contentType, status, err := doBinary(ctx, http.MethodPost, endpoint, spec.AuthHeader, cred,
		"application/json", body, nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, &UpstreamError{StatusCode: status, Body: raw, Provider: spec.ProviderID}
	}
	b64 := toBase64(raw)
	item := ImageData{RevisedPrompt: req.Prompt}
	if strings.EqualFold(req.ResponseFormat, "b64_json") {
		item.B64JSON = b64
	} else {
		mimeType := "image/jpeg"
		if strings.HasPrefix(contentType, "image/") {
			mimeType = strings.Split(contentType, ";")[0]
		}
		item.URL = "data:" + mimeType + ";base64," + b64
	}
	return &ImageResult{Created: time.Now().Unix(), Data: []ImageData{item}}, nil
}

// imageNanoBanana mirrors OmniRoute's asynchronous NanoBanana provider: submit
// a task (flash or pro endpoint), then poll record-info until successFlag is 1.
func imageNanoBanana(ctx context.Context, spec ImageSpec, cred string, req ImageRequest, base string) (*ImageResult, error) {
	pro := req.Model == "nanobanana-pro"
	endpoint := base
	if pro && spec.ProURL != "" {
		endpoint = spec.ProURL
	}
	aspect := req.AspectRatio
	if aspect == "" {
		aspect = sizeToAspect(req.Size)
	}
	resolution := "1K"
	var body map[string]interface{}
	if pro {
		body = map[string]interface{}{"prompt": req.Prompt, "resolution": resolution, "aspectRatio": aspect}
	} else {
		n := req.N
		if n <= 0 {
			n = 1
		}
		body = map[string]interface{}{
			"prompt": req.Prompt, "type": "TEXTTOIAMGE", "numImages": n, "image_size": aspect,
		}
	}
	status, raw, err := doJSON(ctx, http.MethodPost, endpoint, spec.AuthHeader, cred, body, nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, &UpstreamError{StatusCode: status, Body: raw, Provider: spec.ProviderID}
	}
	if parsed := parseOpenAIImages(raw); len(parsed.Data) > 0 {
		return parsed, nil
	}
	submitted := decodeJSON(raw)
	taskID := ""
	if data, ok := submitted["data"].(map[string]interface{}); ok {
		taskID, _ = data["taskId"].(string)
	}
	if taskID == "" {
		taskID, _ = submitted["taskId"].(string)
	}
	if taskID == "" {
		return nil, fmt.Errorf("nanobanana submit returned no taskId: %s", strings.TrimSpace(string(raw)))
	}
	if spec.StatusURL == "" {
		return nil, fmt.Errorf("nanobanana needs its record-info status URL")
	}
	var images []ImageData
	err = poll(ctx, func() (bool, error) {
		st, pollRaw, err := doJSON(ctx, http.MethodGet, spec.StatusURL+"?taskId="+taskID, spec.AuthHeader, cred, nil, nil)
		if err != nil {
			return false, err
		}
		if st < 200 || st >= 300 {
			return false, &UpstreamError{StatusCode: st, Body: pollRaw, Provider: spec.ProviderID}
		}
		job := decodeJSON(pollRaw)
		task, _ := job["data"].(map[string]interface{})
		if task == nil {
			task = job
		}
		switch int(numberValue(task["successFlag"])) {
		case 1:
			images = nanoBananaImages(task, req.Prompt)
			if len(images) == 0 {
				return false, fmt.Errorf("nanobanana finished without an image")
			}
			return true, nil
		case 2, 3:
			message, _ := task["errorMessage"].(string)
			if message == "" {
				message = "nanobanana task failed"
			}
			return false, &UpstreamError{StatusCode: http.StatusBadGateway, Body: []byte(message), Provider: spec.ProviderID}
		}
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	return &ImageResult{Created: time.Now().Unix(), Data: images}, nil
}

func numberValue(value interface{}) float64 {
	f, _ := value.(float64)
	return f
}

// nanoBananaImages pulls result images out of a task record, whose shape varies
// between flash and pro deployments.
func nanoBananaImages(task map[string]interface{}, prompt string) []ImageData {
	if parsed := parseOpenAIImages(mustJSON(task)); len(parsed.Data) > 0 {
		for i := range parsed.Data {
			if parsed.Data[i].RevisedPrompt == "" {
				parsed.Data[i].RevisedPrompt = prompt
			}
		}
		return parsed.Data
	}
	var out []ImageData
	var collect func(value interface{}, depth int)
	collect = func(value interface{}, depth int) {
		if depth > 4 {
			return
		}
		switch v := value.(type) {
		case string:
			if strings.HasPrefix(v, "http") {
				out = append(out, ImageData{URL: v, RevisedPrompt: prompt})
			}
		case []interface{}:
			for _, item := range v {
				collect(item, depth+1)
			}
		case map[string]interface{}:
			for _, key := range []string{"resultImageUrl", "imageUrl", "image_url", "url"} {
				if s, ok := v[key].(string); ok && strings.HasPrefix(s, "http") {
					out = append(out, ImageData{URL: s, RevisedPrompt: prompt})
				}
			}
			for _, key := range []string{"resultUrls", "imageUrls", "images", "response"} {
				if nested, ok := v[key]; ok {
					collect(nested, depth+1)
				}
			}
		}
	}
	collect(task, 0)
	return out
}

func mustJSON(value interface{}) []byte {
	raw, _ := json.Marshal(value)
	return raw
}
