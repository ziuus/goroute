package media

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func fastFamilyPoll(t *testing.T) {
	t.Helper()
	oldInterval, oldTimeout := pollInterval, pollTimeout
	pollInterval = time.Millisecond
	pollTimeout = 5 * time.Second
	t.Cleanup(func() { pollInterval, pollTimeout = oldInterval, oldTimeout })
}

func readJSONBody(t *testing.T, r *http.Request) map[string]interface{} {
	t.Helper()
	raw, _ := io.ReadAll(r.Body)
	var body map[string]interface{}
	_ = json.Unmarshal(raw, &body)
	return body
}

func TestDoMusicElevenLabsReturnsBase64Audio(t *testing.T) {
	var seen map[string]interface{}
	var auth, query string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = readJSONBody(t, r)
		auth = r.Header.Get("xi-api-key")
		query = r.URL.RawQuery
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("ID3-audio"))
	}))
	defer srv.Close()

	result, err := DoMusic(context.Background(), MusicSpec{
		ProviderID: "elevenlabs", BaseURL: srv.URL, Format: "elevenlabs-music", AuthHeader: "xi-api-key",
	}, "key-1", MusicRequest{Model: "music_v1", Prompt: "lofi beat", Duration: 12})
	if err != nil {
		t.Fatalf("DoMusic: %v", err)
	}
	if auth != "key-1" {
		t.Errorf("xi-api-key = %q, want key-1", auth)
	}
	if !strings.Contains(query, "output_format=mp3_44100_128") {
		t.Errorf("output_format query missing: %q", query)
	}
	if seen["model_id"] != "music_v1" || seen["prompt"] != "lofi beat" {
		t.Errorf("upstream body = %v", seen)
	}
	if seen["music_length_ms"] != float64(12000) {
		t.Errorf("music_length_ms = %v, want 12000", seen["music_length_ms"])
	}
	if len(result.Data) != 1 || result.Data[0].Format != "mp3" {
		t.Fatalf("unexpected music result: %+v", result)
	}
	decoded, _ := base64.StdEncoding.DecodeString(result.Data[0].B64JSON)
	if string(decoded) != "ID3-audio" {
		t.Errorf("audio body = %q", decoded)
	}
}

func TestDoMusicMinimaxHexAudioAndEnvelopeError(t *testing.T) {
	mode := "ok"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readJSONBody(t, r)
		if body["model"] != "music-3.0" || body["output_format"] != "hex" {
			t.Errorf("unexpected minimax body: %v", body)
		}
		w.Header().Set("Content-Type", "application/json")
		if mode == "error" {
			_, _ = w.Write([]byte(`{"base_resp":{"status_code":1004,"status_msg":"bad prompt"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"status":2,"audio":"00ff"},"base_resp":{"status_code":0}}`))
	}))
	defer srv.Close()
	spec := MusicSpec{ProviderID: "minimax", BaseURL: srv.URL, Format: "minimax-music", AuthHeader: "bearer"}

	result, err := DoMusic(context.Background(), spec, "k", MusicRequest{Model: "music-3.0", Prompt: "x"})
	if err != nil {
		t.Fatalf("DoMusic: %v", err)
	}
	decoded, _ := base64.StdEncoding.DecodeString(result.Data[0].B64JSON)
	if len(decoded) != 2 || decoded[0] != 0x00 || decoded[1] != 0xff {
		t.Errorf("hex audio was not decoded: %v", decoded)
	}

	mode = "error"
	_, err = DoMusic(context.Background(), spec, "k", MusicRequest{Model: "music-3.0", Prompt: "x"})
	upstream, ok := err.(*UpstreamError)
	if !ok {
		t.Fatalf("expected UpstreamError, got %v", err)
	}
	if upstream.StatusCode != http.StatusBadGateway || !strings.Contains(string(upstream.Body), "bad prompt") {
		t.Errorf("envelope error not surfaced: %+v", upstream)
	}
}

func TestDoMusicGeminiAndVertexInlineAudio(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, ":generateContent"):
			if r.Header.Get("x-goog-api-key") != "g-key" {
				t.Errorf("missing x-goog-api-key")
			}
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"<instrumental>"},{"inlineData":{"mimeType":"audio/wav","data":"QUJD"}}]}}]}`))
		case strings.HasSuffix(r.URL.Path, ":predict"):
			if r.Header.Get("Authorization") != "Bearer gcp-token" {
				t.Errorf("missing Vertex bearer auth")
			}
			_, _ = w.Write([]byte(`{"predictions":[{"bytesBase64Encoded":"WFla"}]}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	gemini, err := DoMusic(context.Background(), MusicSpec{
		ProviderID: "gemini", BaseURL: srv.URL + "/v1beta/models", Format: "gemini-lyria", AuthHeader: "x-goog-api-key",
	}, "g-key", MusicRequest{Model: "lyria-3.5", Prompt: "piano"})
	if err != nil {
		t.Fatalf("gemini music: %v", err)
	}
	if gemini.Data[0].B64JSON != "QUJD" || gemini.Data[0].Format != "wav" {
		t.Errorf("gemini inline audio = %+v", gemini.Data[0])
	}

	vertex, err := DoMusic(context.Background(), MusicSpec{
		ProviderID: "vertex", BaseURL: srv.URL, Format: "vertex-lyria", AuthHeader: "bearer",
	}, "gcp-token", MusicRequest{Model: "lyria-002", Prompt: "piano"})
	if err != nil {
		t.Fatalf("vertex music: %v", err)
	}
	if vertex.Data[0].B64JSON != "WFla" || vertex.Data[0].Format != "wav" {
		t.Errorf("vertex prediction = %+v", vertex.Data[0])
	}
}

func TestDoMusicFalPollsQueue(t *testing.T) {
	fastFamilyPoll(t)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/ace-step":
			body := readJSONBody(t, r)
			if body["tags"] != "ambient" {
				t.Errorf("fal tags = %v", body["tags"])
			}
			_, _ = w.Write([]byte(`{"status_url":"` + srv.URL + `/status","response_url":"` + srv.URL + `/result"}`))
		case r.URL.Path == "/status":
			_, _ = w.Write([]byte(`{"status":"COMPLETED"}`))
		case r.URL.Path == "/result":
			_, _ = w.Write([]byte(`{"audio_file":{"url":"https://cdn.example/track.mp3"}}`))
		default:
			t.Errorf("unexpected fal path %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	result, err := DoMusic(context.Background(), MusicSpec{
		ProviderID: "fal-ai", BaseURL: srv.URL, Format: "fal-ai-music", AuthHeader: "key",
	}, "fal-key", MusicRequest{Model: "ace-step", Prompt: "ambient"})
	if err != nil {
		t.Fatalf("fal music: %v", err)
	}
	if result.Data[0].URL != "https://cdn.example/track.mp3" {
		t.Errorf("fal result = %+v", result.Data[0])
	}
}

func TestDoMusicKIEPollsTask(t *testing.T) {
	fastFamilyPoll(t)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/generate":
			body := readJSONBody(t, r)
			if body["model"] != "V4" {
				t.Errorf("kie suno model = %v, want V4", body["model"])
			}
			_, _ = w.Write([]byte(`{"code":200,"data":{"taskId":"task-1"}}`))
		case "/api/v1/generate/record-info":
			if r.URL.Query().Get("taskId") != "task-1" {
				t.Errorf("kie poll taskId = %q", r.URL.Query().Get("taskId"))
			}
			_, _ = w.Write([]byte(`{"data":{"status":"SUCCESS","response":{"sunoData":[{"audioUrl":"https://cdn.example/suno.mp3"}]}}}`))
		default:
			t.Errorf("unexpected kie path %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	result, err := DoMusic(context.Background(), MusicSpec{
		ProviderID: "kie", BaseURL: srv.URL, Format: "kie-music", AuthHeader: "bearer",
	}, "kie-key", MusicRequest{Model: "suno-v4.0", Prompt: "pop"})
	if err != nil {
		t.Fatalf("kie music: %v", err)
	}
	if result.Data[0].URL != "https://cdn.example/suno.mp3" {
		t.Errorf("kie result = %+v", result.Data[0])
	}
}

func TestDoMusicUdioPollsAndDownloads(t *testing.T) {
	fastFamilyPoll(t)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/generate-proxy":
			if r.Header.Get("Cookie") != "session=abc" {
				t.Errorf("udio cookie header = %q", r.Header.Get("Cookie"))
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"track_ids":["a","b"]}`))
		case "/songs":
			if r.URL.Query().Get("songIds") != "a,b" {
				t.Errorf("udio songIds = %q", r.URL.Query().Get("songIds"))
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"finished":true,"song_path":"` + srv.URL + `/track.mp3"}]`))
		case "/track.mp3":
			_, _ = w.Write([]byte("udio-mp3"))
		default:
			t.Errorf("unexpected udio path %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	result, err := DoMusic(context.Background(), MusicSpec{
		ProviderID: "udio", BaseURL: srv.URL + "/generate-proxy", StatusURL: srv.URL + "/songs",
		Format: "udio-music", AuthHeader: "cookie",
	}, "session=abc", MusicRequest{Model: "udio-default", Prompt: "rock"})
	if err != nil {
		t.Fatalf("udio music: %v", err)
	}
	decoded, _ := base64.StdEncoding.DecodeString(result.Data[0].B64JSON)
	if string(decoded) != "udio-mp3" {
		t.Errorf("udio audio = %q", decoded)
	}
}

func TestDoMusicComfyUIRunsWorkflow(t *testing.T) {
	fastFamilyPoll(t)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/prompt":
			body := readJSONBody(t, r)
			workflow, _ := body["prompt"].(map[string]interface{})
			if _, ok := workflow["7"]; !ok {
				t.Errorf("comfy workflow was not sent: %v", body)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"prompt_id":"p-1"}`))
		case "/history/p-1":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"p-1":{"outputs":{"7":{"audio":[{"filename":"out.wav","subfolder":"","type":"output"}]}}}}`))
		case "/view":
			if r.URL.Query().Get("filename") != "out.wav" {
				t.Errorf("comfy view filename = %q", r.URL.Query().Get("filename"))
			}
			_, _ = w.Write([]byte("wav-bytes"))
		default:
			t.Errorf("unexpected comfy path %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	result, err := DoMusic(context.Background(), MusicSpec{
		ProviderID: "comfyui", BaseURL: srv.URL, Format: "comfyui", AuthHeader: "none",
	}, "", MusicRequest{Model: "stable-audio-open", Prompt: "drone"})
	if err != nil {
		t.Fatalf("comfyui music: %v", err)
	}
	decoded, _ := base64.StdEncoding.DecodeString(result.Data[0].B64JSON)
	if string(decoded) != "wav-bytes" {
		t.Errorf("comfy audio = %q", decoded)
	}
}

func TestDoMusicSyntxUsesChatScope(t *testing.T) {
	fastFamilyPoll(t)
	token := "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.c2ln"
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/chats":
			if r.Header.Get("Origin") != "https://syntx.ai" {
				t.Errorf("syntx origin header missing")
			}
			_, _ = w.Write([]byte(`{"uuid":"chat-1"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/audio/generate":
			if r.URL.Query().Get("ai_name") != "suno" {
				t.Errorf("syntx ai_name = %q", r.URL.Query().Get("ai_name"))
			}
			body := readJSONBody(t, r)
			if body["chat_uuid"] != "chat-1" {
				t.Errorf("syntx chat_uuid = %v", body["chat_uuid"])
			}
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/chats/chat-1/messages":
			_, _ = w.Write([]byte(`{"messages":[{"author_id":-1,"message_object":[{"completed":true,"object_type":"audio","object_url":"https://cdn.example/syntx.mp3"}]}]}`))
		default:
			t.Errorf("unexpected syntx path %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	result, err := DoMusic(context.Background(), MusicSpec{
		ProviderID: "syntx", BaseURL: srv.URL, Format: "syntx-music", AuthHeader: "bearer",
	}, token, MusicRequest{Model: "suno", Prompt: "jazz"})
	if err != nil {
		t.Fatalf("syntx music: %v", err)
	}
	if result.Data[0].URL != "https://cdn.example/syntx.mp3" {
		t.Errorf("syntx result = %+v", result.Data[0])
	}
}

func TestDoMusicRejectsUnknownFormat(t *testing.T) {
	_, err := DoMusic(context.Background(), MusicSpec{ProviderID: "x", BaseURL: "http://x", Format: "nope"}, "", MusicRequest{})
	if err == nil || !strings.Contains(err.Error(), "not implemented") {
		t.Fatalf("expected not implemented, got %v", err)
	}
}

func TestDoOCRMistralAndAzure(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/ocr":
			body := readJSONBody(t, r)
			if body["model"] != "mistral-ocr-latest" {
				t.Errorf("mistral model = %v", body["model"])
			}
			_, _ = w.Write([]byte(`{"pages":[{"index":0,"markdown":"# hello"}],"model":"mistral-ocr-latest","usage_info":{"pages_processed":1}}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, ":analyze"):
			if r.Header.Get("Ocp-Apim-Subscription-Key") != "azure-key" {
				t.Errorf("azure key header missing")
			}
			if r.URL.Query().Get("outputContentFormat") != "markdown" {
				t.Errorf("azure output format = %q", r.URL.Query().Get("outputContentFormat"))
			}
			w.Header().Set("Operation-Location", srv.URL+"/operations/1")
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{}`))
		case r.URL.Path == "/operations/1":
			_, _ = w.Write([]byte(`{"status":"succeeded","analyzeResult":{"content":"page text","pages":[{},{}]}}`))
		default:
			t.Errorf("unexpected OCR path %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	mistral, err := DoOCR(context.Background(), OCRSpec{
		ProviderID: "mistral", BaseURL: srv.URL + "/v1/ocr", Format: "mistral", AuthHeader: "bearer",
	}, "k", OCRRequest{Model: "mistral-ocr-latest", Document: map[string]interface{}{"document_url": "https://x/doc.pdf"}})
	if err != nil {
		t.Fatalf("mistral OCR: %v", err)
	}
	if len(mistral.Pages) != 1 || mistral.Pages[0].Markdown != "# hello" {
		t.Errorf("mistral pages = %+v", mistral.Pages)
	}

	azure, err := DoOCR(context.Background(), OCRSpec{
		ProviderID: "azure-document-intelligence", BaseURL: srv.URL, Format: "azure-di",
		AuthHeader: "Ocp-Apim-Subscription-Key",
	}, "azure-key", OCRRequest{Model: "prebuilt-read", Document: map[string]interface{}{"document_url": "https://x/doc.pdf"}})
	if err != nil {
		t.Fatalf("azure OCR: %v", err)
	}
	if azure.Pages[0].Markdown != "page text" || azure.UsageInfo["pages_processed"] != 2 {
		t.Errorf("azure result = %+v", azure)
	}
}

func TestDoOCRVertexDeepSeekParsesChatShape(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readJSONBody(t, r)
		model, _ := body["model"].(string)
		if model == "deepseek-ocr-maas" {
			t.Errorf("retired model was sent upstream")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"deployed-ocr","choices":[{"message":{"content":"{\"pages\":[{\"index\":0,\"markdown\":\"doc\"}]}"}}],"usage":{"total_tokens":3}}`))
	}))
	defer srv.Close()

	result, err := DoOCR(context.Background(), OCRSpec{
		ProviderID: "vertex-deepseek-ocr", BaseURL: srv.URL, Format: "vertex-deepseek", AuthHeader: "bearer",
	}, "tok", OCRRequest{Model: "deployed-ocr", Document: map[string]interface{}{"image_url": "gs://bucket/doc.png"}})
	if err != nil {
		t.Fatalf("vertex OCR: %v", err)
	}
	if result.Pages[0].Markdown != "doc" || result.Model != "deployed-ocr" {
		t.Errorf("vertex OCR result = %+v", result)
	}
}

func TestDoUpscaleStabilitySyncAndTopazBinary(t *testing.T) {
	png := tinyPNG()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/v2beta/stable-image/upscale/fast"):
			if err := r.ParseMultipartForm(8 << 20); err != nil {
				t.Errorf("stability multipart: %v", err)
			}
			if r.FormValue("output_format") != "png" {
				t.Errorf("stability output_format = %q", r.FormValue("output_format"))
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"image":"c3RhYmxl","finish_reason":"SUCCESS"}`))
		case r.URL.Path == "/image/v1/enhance":
			if r.Header.Get("X-Api-Key") != "topaz-key" {
				t.Errorf("topaz auth header = %q", r.Header.Get("X-Api-Key"))
			}
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("topaz-bytes"))
		default:
			t.Errorf("unexpected upscale path %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	stability, err := DoUpscale(context.Background(), UpscaleSpec{
		ProviderID: "stability-ai", BaseURL: srv.URL, Format: "stability-upscale", AuthHeader: "bearer",
	}, "k", UpscaleRequest{Model: "fast", Image: "data:image/png;base64," + base64.StdEncoding.EncodeToString(png)})
	if err != nil {
		t.Fatalf("stability upscale: %v", err)
	}
	if stability.Data[0].B64JSON != "c3RhYmxl" {
		t.Errorf("stability image = %+v", stability.Data[0])
	}

	topaz, err := DoUpscale(context.Background(), UpscaleSpec{
		ProviderID: "topaz", BaseURL: srv.URL, Format: "topaz-upscale", AuthHeader: "x-api-key",
	}, "topaz-key", UpscaleRequest{
		Model: "topaz-enhance", Factor: 2,
		Image: "data:image/png;base64," + base64.StdEncoding.EncodeToString(png),
	})
	if err != nil {
		t.Fatalf("topaz upscale: %v", err)
	}
	decoded, _ := base64.StdEncoding.DecodeString(topaz.Data[0].B64JSON)
	if string(decoded) != "topaz-bytes" {
		t.Errorf("topaz bytes = %q", decoded)
	}
}

func TestDoUpscaleStabilityCreativePolls(t *testing.T) {
	fastFamilyPoll(t)
	png := tinyPNG()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/upscale/creative"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"job-9"}`))
		case r.URL.Path == "/v2beta/results/job-9":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"image":"Y3JlYXRpdmU="}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	result, err := DoUpscale(context.Background(), UpscaleSpec{
		ProviderID: "stability-ai", BaseURL: srv.URL, Format: "stability-upscale", AuthHeader: "bearer",
	}, "k", UpscaleRequest{
		Model: "creative", Prompt: "a castle",
		Image: "data:image/png;base64," + base64.StdEncoding.EncodeToString(png),
	})
	if err != nil {
		t.Fatalf("creative upscale: %v", err)
	}
	if result.Data[0].B64JSON != "Y3JlYXRpdmU=" {
		t.Errorf("creative image = %+v", result.Data[0])
	}
}

func TestDoUpscaleRejectsMissingPromptAsInvalidInput(t *testing.T) {
	_, err := DoUpscale(context.Background(), UpscaleSpec{
		ProviderID: "stability-ai", BaseURL: "http://127.0.0.1:1", Format: "stability-upscale",
	}, "k", UpscaleRequest{
		Model: "conservative",
		Image: "data:image/png;base64," + base64.StdEncoding.EncodeToString(tinyPNG()),
	})
	if _, ok := err.(*InvalidInputError); !ok {
		t.Fatalf("expected InvalidInputError, got %v", err)
	}
}

func TestDoUpscaleSyntxUploadsAndPolls(t *testing.T) {
	fastFamilyPoll(t)
	oldPoll := pollInterval
	pollInterval = time.Millisecond
	t.Cleanup(func() { pollInterval = oldPoll })
	token := "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.c2ln"
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/chats/upload-files":
			_, _ = w.Write([]byte(`{"files":[{"url":"https://cdn.example/source.png"}]}`))
		case r.URL.Path == "/api/v1/chats":
			_, _ = w.Write([]byte(`{"uuid":"chat-up"}`))
		case r.URL.Path == "/api/v1/design/generate":
			if r.URL.Query().Get("ai_name") != "magnific" {
				t.Errorf("syntx upscale ai_name = %q", r.URL.Query().Get("ai_name"))
			}
			_, _ = w.Write([]byte(`{}`))
		case r.URL.Path == "/api/v1/chats/chat-up/messages":
			_, _ = w.Write([]byte(`{"messages":[{"author_id":-1,"message_object":[{"completed":true,"object_type":"image","object_url":"https://cdn.example/upscaled.png"}]}]}`))
		default:
			t.Errorf("unexpected syntx upscale path %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	result, err := DoUpscale(context.Background(), UpscaleSpec{
		ProviderID: "syntx", BaseURL: srv.URL, Format: "syntx-upscale", AuthHeader: "bearer",
	}, token, UpscaleRequest{
		Model: "magnific", Factor: 2,
		Image: "data:image/png;base64," + base64.StdEncoding.EncodeToString(tinyPNG()),
	})
	if err != nil {
		t.Fatalf("syntx upscale: %v", err)
	}
	if result.Data[0].URL != "https://cdn.example/upscaled.png" {
		t.Errorf("syntx upscale result = %+v", result.Data[0])
	}
}

// tinyPNG is a 1x1 PNG used as the upscale source.
func tinyPNG() []byte {
	raw, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==")
	return raw
}

func TestDoImageSegmindRawBytes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/flux-schnell" {
			t.Errorf("segmind path = %s", r.URL.Path)
		}
		if r.Header.Get("x-api-key") != "seg-key" {
			t.Errorf("segmind x-api-key = %q", r.Header.Get("x-api-key"))
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("png-result"))
	}))
	defer srv.Close()

	result, err := DoImage(context.Background(), ImageSpec{
		ProviderID: "segmind", BaseURL: srv.URL + "/v1", Format: "segmind", AuthHeader: "x-api-key",
	}, "seg-key", ImageRequest{Model: "flux-schnell", Prompt: "cat", Size: "512x512"})
	if err != nil {
		t.Fatalf("segmind image: %v", err)
	}
	if !strings.HasPrefix(result.Data[0].URL, "data:image/png;base64,") {
		t.Errorf("segmind image URL = %q", result.Data[0].URL)
	}
}

func TestDoImageNanoBananaPollsTask(t *testing.T) {
	fastFamilyPoll(t)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/generate":
			body := readJSONBody(t, r)
			if body["type"] != "TEXTTOIAMGE" {
				t.Errorf("nanobanana body = %v", body)
			}
			_, _ = w.Write([]byte(`{"data":{"taskId":"nb-1"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/record-info":
			if r.URL.Query().Get("taskId") != "nb-1" {
				t.Errorf("nanobanana taskId = %q", r.URL.Query().Get("taskId"))
			}
			_, _ = w.Write([]byte(`{"data":{"successFlag":1,"response":{"resultImageUrl":"https://cdn.example/nb.png"}}}`))
		default:
			t.Errorf("unexpected nanobanana path %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	result, err := DoImage(context.Background(), ImageSpec{
		ProviderID: "nanobanana", BaseURL: srv.URL + "/generate", StatusURL: srv.URL + "/record-info",
		Format: "nanobanana", AuthHeader: "bearer",
	}, "nb-key", ImageRequest{Model: "nanobanana-flash", Prompt: "cat"})
	if err != nil {
		t.Fatalf("nanobanana image: %v", err)
	}
	if result.Data[0].URL != "https://cdn.example/nb.png" {
		t.Errorf("nanobanana image = %+v", result.Data[0])
	}
}

func TestDoVideoSegmindRawBytes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "seg-key" {
			t.Errorf("segmind video auth = %q", r.Header.Get("x-api-key"))
		}
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = w.Write([]byte("mp4-result"))
	}))
	defer srv.Close()

	result, err := DoVideo(context.Background(), VideoSpec{
		ProviderID: "segmind", BaseURL: srv.URL + "/v1", Format: "segmind", AuthHeader: "x-api-key",
	}, "seg-key", VideoRequest{Model: "kling", Prompt: "waves"})
	if err != nil {
		t.Fatalf("segmind video: %v", err)
	}
	decoded, _ := base64.StdEncoding.DecodeString(result.Data[0].B64JSON)
	if string(decoded) != "mp4-result" || result.Data[0].Format != "mp4" {
		t.Errorf("segmind video = %+v", result.Data[0])
	}
}
