package media

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// MusicSpec is the catalog subset needed to call a music generation endpoint.
type MusicSpec struct {
	ProviderID string
	BaseURL    string
	StatusURL  string
	Format     string
	AuthHeader string
}

// MusicRequest is the wire-agnostic music request. Providers that do not
// understand a field simply do not receive it.
type MusicRequest struct {
	Model        string
	Prompt       string
	Lyrics       string
	Duration     float64
	Instrumental bool
	OutputFormat string
	// Options carries provider-specific pass-through fields (seed, steps,
	// composition_plan, audio_setting, ...) straight from the caller.
	Options map[string]interface{}
}

// MusicData is one generated track, matching OpenAI's image-style envelope.
type MusicData struct {
	URL     string `json:"url,omitempty"`
	B64JSON string `json:"b64_json,omitempty"`
	Format  string `json:"format,omitempty"`
}

type MusicResult struct {
	Created int64       `json:"created"`
	Data    []MusicData `json:"data"`
}

// DoMusic dispatches one music request to the provider's wire protocol.
func DoMusic(ctx context.Context, spec MusicSpec, credential string, req MusicRequest) (*MusicResult, error) {
	if spec.BaseURL == "" {
		return nil, fmt.Errorf("provider %s has no music endpoint", spec.ProviderID)
	}
	base := strings.TrimSuffix(spec.BaseURL, "/")
	switch spec.Format {
	case "elevenlabs-music":
		return musicElevenLabs(ctx, spec, credential, req, base)
	case "minimax-music":
		return musicMinimax(ctx, spec, credential, req, base)
	case "gemini-lyria":
		return musicGemini(ctx, spec, credential, req, base)
	case "vertex-lyria":
		return musicVertex(ctx, spec, credential, req, base)
	case "fal-ai-music":
		return musicFal(ctx, spec, credential, req, base)
	case "kie-music":
		return musicKie(ctx, spec, credential, req, base)
	case "udio-music":
		return musicUdio(ctx, spec, credential, req, base)
	case "comfyui":
		return musicComfyUI(ctx, spec, credential, req, base)
	case "syntx-music":
		return musicSyntx(ctx, spec, credential, req, base)
	}
	return nil, fmt.Errorf("music format %q is not implemented", spec.Format)
}

func musicElevenLabs(ctx context.Context, spec MusicSpec, cred string, req MusicRequest, base string) (*MusicResult, error) {
	outputFormat := req.OutputFormat
	if outputFormat == "" {
		outputFormat = "mp3_44100_128"
	}
	endpoint := base
	if !strings.Contains(endpoint, "?") {
		endpoint += "?output_format=" + outputFormat
	}
	body := map[string]interface{}{"model_id": req.Model, "prompt": req.Prompt}
	if req.Duration > 0 {
		body["music_length_ms"] = int(req.Duration * 1000)
	}
	if req.Instrumental {
		body["force_instrumental"] = true
	}
	for key, value := range req.Options {
		body[key] = value
	}
	raw, contentType, status, err := doBinary(ctx, http.MethodPost, endpoint, spec.AuthHeader, cred,
		"application/json", body, nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, &UpstreamError{StatusCode: status, Body: raw, Provider: spec.ProviderID}
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("elevenlabs returned empty audio")
	}
	if contentType != "" && !strings.Contains(contentType, "audio/") &&
		!strings.Contains(contentType, "application/octet-stream") {
		return nil, fmt.Errorf("elevenlabs returned a non-audio response (%s)", contentType)
	}
	format := mapMIMEToAudioFormat(contentType, outputFormat)
	return &MusicResult{Created: time.Now().Unix(), Data: []MusicData{{B64JSON: toBase64(raw), Format: format}}}, nil
}

func musicMinimax(ctx context.Context, spec MusicSpec, cred string, req MusicRequest, base string) (*MusicResult, error) {
	audioSetting := "mp3"
	body := map[string]interface{}{
		"model":         req.Model,
		"stream":        false,
		"output_format": "hex",
		"prompt":        req.Prompt,
	}
	if req.Lyrics != "" {
		body["lyrics"] = req.Lyrics
	}
	if req.Instrumental {
		body["is_instrumental"] = true
	}
	if opts, ok := req.Options["audio_setting"].(map[string]interface{}); ok {
		body["audio_setting"] = opts
		if format, ok := opts["format"].(string); ok && format != "" {
			audioSetting = format
		}
	}
	for key, value := range req.Options {
		if key == "audio_setting" || key == "stream" || key == "output_format" {
			continue
		}
		body[key] = value
	}
	status, raw, err := doJSON(ctx, http.MethodPost, base, spec.AuthHeader, cred, body, nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, &UpstreamError{StatusCode: status, Body: raw, Provider: spec.ProviderID}
	}
	if msg := baseRespError(raw); msg != "" {
		return nil, &UpstreamError{StatusCode: http.StatusBadGateway, Body: []byte(msg), Provider: spec.ProviderID}
	}
	data, _ := decodeJSON(raw)["data"].(map[string]interface{})
	if data == nil {
		return nil, fmt.Errorf("minimax returned no data envelope")
	}
	if code, ok := data["status"].(float64); ok && code == 1 {
		return nil, fmt.Errorf("minimax music generation is still in progress; retry the request")
	}
	audio, _ := data["audio"].(string)
	if audio == "" {
		return nil, fmt.Errorf("minimax music generation returned no audio")
	}
	decoded, err := hex.DecodeString(audio)
	if err != nil || len(decoded) == 0 {
		return nil, fmt.Errorf("minimax music generation returned invalid hex audio")
	}
	return &MusicResult{Created: time.Now().Unix(), Data: []MusicData{{B64JSON: toBase64(decoded), Format: audioSetting}}}, nil
}

func musicGemini(ctx context.Context, spec MusicSpec, cred string, req MusicRequest, base string) (*MusicResult, error) {
	model := strings.TrimPrefix(req.Model, "models/")
	endpoint := base + "/" + model + ":generateContent"
	body := map[string]interface{}{
		"contents": []map[string]interface{}{{
			"role":  "user",
			"parts": []map[string]interface{}{{"text": req.Prompt}},
		}},
	}
	status, raw, err := doJSON(ctx, http.MethodPost, endpoint, spec.AuthHeader, cred, body, nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, &UpstreamError{StatusCode: status, Body: raw, Provider: spec.ProviderID}
	}
	audio, mime := inlineAudio(decodeJSON(raw))
	if audio == "" {
		return nil, fmt.Errorf("gemini lyria returned no audio content")
	}
	format := "mp3"
	if mime != "" {
		format = mapMIMEToAudioFormat(mime, "mp3")
	}
	return &MusicResult{Created: time.Now().Unix(), Data: []MusicData{{B64JSON: audio, Format: format}}}, nil
}

func musicVertex(ctx context.Context, spec MusicSpec, cred string, req MusicRequest, base string) (*MusicResult, error) {
	model := req.Model
	if model == "" {
		model = "lyria-002"
	}
	endpoint := base + "/publishers/google/models/" + model + ":predict"
	instance := map[string]interface{}{"prompt": req.Prompt}
	parameters := map[string]interface{}{}
	if opts := req.Options; opts != nil {
		if v, ok := opts["negative_prompt"].(string); ok && v != "" {
			instance["negative_prompt"] = v
		}
		if v, ok := opts["seed"].(float64); ok {
			instance["seed"] = v
		}
		if v, ok := opts["sample_count"].(float64); ok {
			parameters["sample_count"] = v
		}
	}
	status, raw, err := doJSON(ctx, http.MethodPost, endpoint, spec.AuthHeader, cred, map[string]interface{}{
		"instances": []interface{}{instance}, "parameters": parameters,
	}, nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, &UpstreamError{StatusCode: status, Body: raw, Provider: spec.ProviderID}
	}
	data := decodeJSON(raw)
	predictions, _ := data["predictions"].([]interface{})
	var b64 string
	for _, p := range predictions {
		if m, ok := p.(map[string]interface{}); ok {
			if s, ok := m["bytesBase64Encoded"].(string); ok && s != "" {
				b64 = s
				break
			}
		}
	}
	if b64 == "" {
		return nil, fmt.Errorf("vertex lyria returned no audio")
	}
	return &MusicResult{Created: time.Now().Unix(), Data: []MusicData{{B64JSON: b64, Format: "wav"}}}, nil
}

func musicFal(ctx context.Context, spec MusicSpec, cred string, req MusicRequest, base string) (*MusicResult, error) {
	endpoint := base + "/" + strings.TrimPrefix(req.Model, "/")
	body := map[string]interface{}{"tags": req.Prompt}
	if req.Lyrics != "" {
		body["lyrics"] = req.Lyrics
	}
	if req.Duration > 0 {
		duration := req.Duration
		if duration < 5 {
			duration = 5
		}
		if duration > 240 {
			duration = 240
		}
		body["duration"] = duration
	}
	for key, value := range req.Options {
		body[key] = value
	}
	status, raw, err := doJSON(ctx, http.MethodPost, endpoint, spec.AuthHeader, cred, body, nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, &UpstreamError{StatusCode: status, Body: raw, Provider: spec.ProviderID}
	}
	job := decodeJSON(raw)
	statusURL, _ := job["status_url"].(string)
	responseURL, _ := job["response_url"].(string)
	if statusURL == "" {
		if url := audioURLFrom(job); url != "" {
			return musicURLResult(url, req.OutputFormat), nil
		}
		return nil, fmt.Errorf("fal-ai-music returned no status_url: %s", strings.TrimSpace(string(raw)))
	}
	err = poll(ctx, func() (bool, error) {
		st, pollRaw, err := doJSON(ctx, http.MethodGet, statusURL, spec.AuthHeader, cred, nil, nil)
		if err != nil {
			return false, err
		}
		if err := relay(spec.ProviderID, st, pollRaw); err != nil {
			return false, err
		}
		switch strings.ToUpper(fmt.Sprint(decodeJSON(pollRaw)["status"])) {
		case "COMPLETED":
			return true, nil
		case "FAILED", "CANCELLED":
			return false, fmt.Errorf("fal-ai-music job failed: %s", strings.TrimSpace(string(pollRaw)))
		}
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	if responseURL != "" {
		st, resultRaw, err := doJSON(ctx, http.MethodGet, responseURL, spec.AuthHeader, cred, nil, nil)
		if err != nil {
			return nil, err
		}
		if err := relay(spec.ProviderID, st, resultRaw); err != nil {
			return nil, err
		}
		if url := audioURLFrom(decodeJSON(resultRaw)); url != "" {
			return musicURLResult(url, req.OutputFormat), nil
		}
	}
	return nil, fmt.Errorf("fal-ai-music completed without an audio URL")
}

func musicKie(ctx context.Context, spec MusicSpec, cred string, req MusicRequest, base string) (*MusicResult, error) {
	market := strings.Contains(req.Model, "/")
	var createURL string
	body := map[string]interface{}{}
	if market {
		createURL = base + "/api/v1/jobs/createTask"
		body["model"] = req.Model
		body["input"] = map[string]interface{}{"prompt": req.Prompt, "instrumental": true}
	} else {
		createURL = base + "/api/v1/generate"
		body["prompt"] = req.Prompt
		body["customMode"] = false
		body["instrumental"] = true
		body["model"] = kieSunoModel(req.Model)
	}
	status, raw, err := doJSON(ctx, http.MethodPost, createURL, spec.AuthHeader, cred, body, nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, &UpstreamError{StatusCode: status, Body: raw, Provider: spec.ProviderID}
	}
	taskID := kieTaskID(decodeJSON(raw))
	if taskID == "" {
		return nil, fmt.Errorf("kie returned no taskId: %s", strings.TrimSpace(string(raw)))
	}
	statusURL := spec.StatusURL
	if statusURL == "" {
		if market {
			statusURL = base + "/api/v1/jobs/recordInfo"
		} else {
			statusURL = base + "/api/v1/generate/record-info"
		}
	}
	var tracks []MusicData
	err = poll(ctx, func() (bool, error) {
		st, pollRaw, err := doJSON(ctx, http.MethodGet, statusURL+"?taskId="+taskID, spec.AuthHeader, cred, nil, nil)
		if err != nil {
			return false, err
		}
		if err := relay(spec.ProviderID, st, pollRaw); err != nil {
			return false, err
		}
		record := decodeJSON(pollRaw)
		state := strings.ToUpper(kieState(record))
		switch state {
		case "SUCCESS", "SUCCEEDED", "COMPLETED", "FINISHED":
			tracks = kieTracks(record)
			return true, nil
		case "FAIL", "FAILED", "ERROR", "FAILURE":
			return false, fmt.Errorf("kie music task failed: %s", strings.TrimSpace(string(pollRaw)))
		}
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	if len(tracks) == 0 {
		return nil, fmt.Errorf("kie music completed without an audio URL")
	}
	return &MusicResult{Created: time.Now().Unix(), Data: tracks}, nil
}

func musicUdio(ctx context.Context, spec MusicSpec, cred string, req MusicRequest, base string) (*MusicResult, error) {
	body := map[string]interface{}{"prompt": req.Prompt, "samplerOptions": map[string]interface{}{"seed": -1}}
	status, raw, err := doJSON(ctx, http.MethodPost, base, "cookie", cred, body, nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, &UpstreamError{StatusCode: status, Body: raw, Provider: spec.ProviderID}
	}
	ids := stringSlice(decodeJSON(raw)["track_ids"])
	if len(ids) == 0 {
		return nil, fmt.Errorf("udio returned no track ids")
	}
	statusURL := spec.StatusURL
	if statusURL == "" {
		statusURL = "https://www.udio.com/api/songs"
	}
	var songPath string
	err = poll(ctx, func() (bool, error) {
		st, pollRaw, err := doJSON(ctx, http.MethodGet, statusURL+"?songIds="+strings.Join(ids, ","), "cookie", cred, nil, nil)
		if err != nil {
			return false, err
		}
		if err := relay(spec.ProviderID, st, pollRaw); err != nil {
			return false, err
		}
		for _, item := range decodeJSONList(pollRaw) {
			finished, _ := item["finished"].(bool)
			path, _ := item["song_path"].(string)
			if finished && path != "" {
				songPath = path
				return true, nil
			}
		}
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	b64, err := fetchBinary(ctx, songPath)
	if err != nil {
		return nil, fmt.Errorf("udio audio download failed: %w", err)
	}
	return &MusicResult{Created: time.Now().Unix(), Data: []MusicData{{B64JSON: b64, Format: "mp3"}}}, nil
}

// comfyWorkflow mirrors OmniRoute's Stable Audio / MusicGen workflow graph.
func comfyWorkflow(req MusicRequest) map[string]interface{} {
	duration := req.Duration
	if duration <= 0 {
		duration = 10
	}
	steps, cfg := 100.0, 7.0
	if v, ok := req.Options["steps"].(float64); ok && v > 0 {
		steps = v
	}
	if v, ok := req.Options["cfg_scale"].(float64); ok && v > 0 {
		cfg = v
	}
	return map[string]interface{}{
		"1": map[string]interface{}{"class_type": "CheckpointLoaderSimple", "inputs": map[string]interface{}{"ckpt_name": req.Model}},
		"2": map[string]interface{}{"class_type": "CLIPTextEncode", "inputs": map[string]interface{}{"text": req.Prompt, "clip": []interface{}{"1", 1}}},
		"3": map[string]interface{}{"class_type": "CLIPTextEncode", "inputs": map[string]interface{}{"text": "", "clip": []interface{}{"1", 1}}},
		"4": map[string]interface{}{"class_type": "EmptyLatentAudio", "inputs": map[string]interface{}{"seconds": duration}},
		"5": map[string]interface{}{"class_type": "KSampler", "inputs": map[string]interface{}{
			"seed": int(time.Now().UnixNano() % 2_147_483_647), "steps": steps, "cfg": cfg,
			"sampler_name": "euler", "scheduler": "normal", "denoise": 1,
			"model": []interface{}{"1", 0}, "positive": []interface{}{"2", 0},
			"negative": []interface{}{"3", 0}, "latent_image": []interface{}{"4", 0},
		}},
		"6": map[string]interface{}{"class_type": "VAEDecodeAudio", "inputs": map[string]interface{}{"samples": []interface{}{"5", 0}, "vae": []interface{}{"1", 2}}},
		"7": map[string]interface{}{"class_type": "SaveAudio", "inputs": map[string]interface{}{"filename_prefix": "goroute_music", "audio": []interface{}{"6", 0}}},
	}
}

func musicComfyUI(ctx context.Context, spec MusicSpec, cred string, req MusicRequest, base string) (*MusicResult, error) {
	status, raw, err := doJSON(ctx, http.MethodPost, base+"/prompt", "none", cred,
		map[string]interface{}{"prompt": comfyWorkflow(req), "client_id": "goroute"}, nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, &UpstreamError{StatusCode: status, Body: raw, Provider: spec.ProviderID}
	}
	promptID, _ := decodeJSON(raw)["prompt_id"].(string)
	if promptID == "" {
		return nil, fmt.Errorf("comfyui returned no prompt_id")
	}
	var outputs map[string]interface{}
	err = poll(ctx, func() (bool, error) {
		st, pollRaw, err := doJSON(ctx, http.MethodGet, base+"/history/"+promptID, "none", cred, nil, nil)
		if err != nil {
			return false, err
		}
		if err := relay(spec.ProviderID, st, pollRaw); err != nil {
			return false, err
		}
		history := decodeJSON(pollRaw)
		if entry, ok := history[promptID].(map[string]interface{}); ok {
			if out, ok := entry["outputs"].(map[string]interface{}); ok && len(out) > 0 {
				outputs = out
				return true, nil
			}
		}
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	var data []MusicData
	for _, node := range outputs {
		nm, _ := node.(map[string]interface{})
		if nm == nil {
			continue
		}
		for _, key := range []string{"audio", "gifs", "videos"} {
			files, _ := nm[key].([]interface{})
			for _, f := range files {
				fm, _ := f.(map[string]interface{})
				filename, _ := fm["filename"].(string)
				if filename == "" {
					continue
				}
				subfolder, _ := fm["subfolder"].(string)
				fileType, _ := fm["type"].(string)
				viewURL := base + "/view?filename=" + filename
				if subfolder != "" {
					viewURL += "&subfolder=" + subfolder
				}
				if fileType != "" {
					viewURL += "&type=" + fileType
				}
				b64, err := fetchBinary(ctx, viewURL)
				if err != nil {
					return nil, fmt.Errorf("comfyui output download failed: %w", err)
				}
				data = append(data, MusicData{B64JSON: b64, Format: "wav"})
			}
		}
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("comfyui workflow produced no audio files")
	}
	return &MusicResult{Created: time.Now().Unix(), Data: data}, nil
}

// musicSyntx runs SYNTX's chat-scoped audio generation: create a chat, submit
// the generate call, then poll the chat's assistant messages for the media URL.
func musicSyntx(ctx context.Context, spec MusicSpec, cred string, req MusicRequest, base string) (*MusicResult, error) {
	aiName, modelType := syntxTarget(req.Model, "suno")
	chatUUID, err := syntxCreateChat(ctx, base, cred, "audio", req.Prompt)
	if err != nil {
		return nil, err
	}
	settings := map[string]interface{}{"model_type": modelType}
	if req.Instrumental {
		settings["is_instrumental"] = true
	}
	if req.Duration > 0 {
		settings["duration"] = req.Duration
	}
	status, raw, err := syntxJSON(ctx, http.MethodPost, base+"/api/v1/audio/generate?ai_name="+aiName, cred,
		map[string]interface{}{"chat_uuid": chatUUID, "prompt": req.Prompt, "settings": settings})
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, &UpstreamError{StatusCode: status, Body: raw, Provider: spec.ProviderID}
	}
	urls := syntxImmediateURLs(raw, "audio")
	if len(urls) == 0 {
		urls, err = syntxPollMedia(ctx, base, cred, chatUUID, "audio")
		if err != nil {
			return nil, err
		}
	}
	if len(urls) == 0 {
		return nil, fmt.Errorf("syntx music completed without an audio URL")
	}
	data := make([]MusicData, 0, len(urls))
	for _, url := range urls {
		data = append(data, MusicData{URL: url, Format: "mp3"})
	}
	return &MusicResult{Created: time.Now().Unix(), Data: data}, nil
}

// ─── helpers ────────────────────────────────────────────────────────────────

func musicURLResult(url, format string) *MusicResult {
	if format == "" {
		format = "mp3"
	}
	return &MusicResult{Created: time.Now().Unix(), Data: []MusicData{{URL: url, Format: format}}}
}

func doBinary(ctx context.Context, method, url, authHeader, credential, contentType string, body interface{}, extra map[string]string) ([]byte, string, int, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, "", 0, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return nil, "", 0, err
	}
	if body != nil && contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	setAuth(req, authHeader, credential)
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, "", 0, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024*1024))
	return raw, resp.Header.Get("Content-Type"), resp.StatusCode, nil
}

func inlineAudio(data map[string]interface{}) (string, string) {
	candidates, _ := data["candidates"].([]interface{})
	for _, c := range candidates {
		cm, _ := c.(map[string]interface{})
		content, _ := cm["content"].(map[string]interface{})
		parts, _ := content["parts"].([]interface{})
		for _, p := range parts {
			pm, _ := p.(map[string]interface{})
			inline, _ := pm["inlineData"].(map[string]interface{})
			if inline == nil {
				continue
			}
			if b64, _ := inline["data"].(string); b64 != "" {
				mime, _ := inline["mimeType"].(string)
				return b64, mime
			}
		}
	}
	return "", ""
}

func mapMIMEToAudioFormat(contentType, fallback string) string {
	base := strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))
	switch base {
	case "audio/mpeg", "audio/mp3":
		return "mp3"
	case "audio/wav", "audio/x-wav", "audio/wave":
		return "wav"
	case "audio/ogg":
		return "ogg"
	case "audio/flac":
		return "flac"
	case "audio/aac":
		return "aac"
	case "audio/mp4":
		return "m4a"
	}
	if fallback != "" {
		return strings.Split(fallback, "_")[0]
	}
	return "mp3"
}

func audioURLFrom(job map[string]interface{}) string {
	for _, key := range []string{"audio_file", "audio"} {
		if m, ok := job[key].(map[string]interface{}); ok {
			if url, ok := m["url"].(string); ok && url != "" {
				return url
			}
		}
	}
	for _, key := range []string{"audio_url", "url", "output_url", "download_url", "song_path"} {
		if s, ok := job[key].(string); ok && strings.HasPrefix(s, "http") {
			return s
		}
	}
	for _, key := range []string{"data", "results", "output", "audios", "audio"} {
		list, ok := job[key].([]interface{})
		if !ok {
			continue
		}
		for _, item := range list {
			switch v := item.(type) {
			case string:
				if strings.HasPrefix(v, "http") {
					return v
				}
			case map[string]interface{}:
				for _, k := range []string{"url", "audio_url", "audioUrl"} {
					if s, ok := v[k].(string); ok && s != "" {
						return s
					}
				}
			}
		}
	}
	return ""
}

func stringSlice(value interface{}) []string {
	list, _ := value.([]interface{})
	out := make([]string, 0, len(list))
	for _, item := range list {
		if s, ok := item.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}

func decodeJSONList(raw []byte) []map[string]interface{} {
	var list []map[string]interface{}
	if err := json.Unmarshal(raw, &list); err == nil {
		return list
	}
	data := decodeJSON(raw)
	if inner, ok := data["data"].([]interface{}); ok {
		for _, item := range inner {
			if m, ok := item.(map[string]interface{}); ok {
				list = append(list, m)
			}
		}
	}
	return list
}

func kieSunoModel(model string) string {
	switch model {
	case "suno-v3.5":
		return "V3_5"
	case "suno-v4.0":
		return "V4"
	}
	return model
}

func kieTaskID(record map[string]interface{}) string {
	for _, container := range []map[string]interface{}{record, mapOrNil(record["data"])} {
		for _, key := range []string{"taskId", "task_id", "id"} {
			if s, ok := container[key].(string); ok && s != "" {
				return s
			}
			if f, ok := container[key].(float64); ok {
				return fmt.Sprintf("%.0f", f)
			}
		}
	}
	return ""
}

func kieState(record map[string]interface{}) string {
	if state, ok := record["state"].(string); ok && state != "" {
		return state
	}
	data := mapOrNil(record["data"])
	for _, key := range []string{"status", "state"} {
		if s, ok := data[key].(string); ok && s != "" {
			return s
		}
		if f, ok := data[key].(float64); ok {
			// KIE's numeric state: 1 success, 2/3 pending/failed.
			if f == 1 {
				return "success"
			}
		}
	}
	if code, ok := record["code"].(float64); ok && code == 200 {
		return "success"
	}
	return ""
}

func kieTracks(record map[string]interface{}) []MusicData {
	var tracks []MusicData
	collect := func(items []interface{}) {
		for _, item := range items {
			switch v := item.(type) {
			case string:
				if strings.HasPrefix(v, "http") {
					tracks = append(tracks, MusicData{URL: v, Format: "mp3"})
				}
			case map[string]interface{}:
				for _, key := range []string{"audioUrl", "audio_url", "url"} {
					if s, ok := v[key].(string); ok && s != "" {
						tracks = append(tracks, MusicData{URL: s, Format: "mp3"})
						break
					}
				}
			}
		}
	}
	data := mapOrNil(record["data"])
	response := mapOrNil(data["response"])
	for _, container := range []map[string]interface{}{response, data, record} {
		for _, key := range []string{"sunoData", "data", "result"} {
			if list, ok := container[key].([]interface{}); ok && len(list) > 0 {
				collect(list)
				if len(tracks) > 0 {
					return tracks
				}
			}
		}
	}
	for _, key := range []string{"audioUrl", "audio_url", "url"} {
		if s, ok := response[key].(string); ok && s != "" {
			return []MusicData{{URL: s, Format: "mp3"}}
		}
	}
	return tracks
}

func mapOrNil(value interface{}) map[string]interface{} {
	m, _ := value.(map[string]interface{})
	if m == nil {
		return map[string]interface{}{}
	}
	return m
}
