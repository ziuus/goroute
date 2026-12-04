package proxy

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ziuus/goroute/pkg/catalog"
)

// overrideFamilyEndpoint points a generated entry's music/OCR/upscale endpoint
// at a stub upstream so the full route dispatch is exercised offline.
func overrideFamilyEndpoint(t *testing.T, id, family, endpoint string) {
	t.Helper()
	for i := range catalog.OmniRouteRegistry {
		entry := &catalog.OmniRouteRegistry[i]
		if entry.ID != id {
			continue
		}
		index := i
		switch family {
		case "music":
			original := entry.MusicBaseURL
			entry.MusicBaseURL = endpoint
			t.Cleanup(func() { catalog.OmniRouteRegistry[index].MusicBaseURL = original })
		case "ocr":
			original := entry.OCRBaseURL
			entry.OCRBaseURL = endpoint
			t.Cleanup(func() { catalog.OmniRouteRegistry[index].OCRBaseURL = original })
		case "upscale":
			original := entry.UpscaleBaseURL
			entry.UpscaleBaseURL = endpoint
			t.Cleanup(func() { catalog.OmniRouteRegistry[index].UpscaleBaseURL = original })
		case "audio":
			original := entry.AudioBaseURL
			entry.AudioBaseURL = endpoint
			t.Cleanup(func() { catalog.OmniRouteRegistry[index].AudioBaseURL = original })
		default:
			t.Fatalf("unknown family %q", family)
		}
		return
	}
	t.Fatalf("catalog entry %q not found", id)
}

func TestMusicGenerationsRouteDispatches(t *testing.T) {
	var received map[string]interface{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &received)
		if r.Header.Get("xi-api-key") != "music-key" {
			t.Errorf("upstream auth = %q", r.Header.Get("xi-api-key"))
		}
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("mp3-bytes"))
	}))
	defer upstream.Close()
	overrideFamilyEndpoint(t, "elevenlabs", "music", upstream.URL)

	ts := newSpecialtyServer(t, "providers:\n  - id: elevenlabs\n    api_key: music-key\n")
	status, body := postJSON(t, ts.URL+"/v1/music/generations",
		`{"model":"elevenlabs/music_v1","prompt":"calm piano","duration":8}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d body = %s", status, body)
	}
	if received["model_id"] != "music_v1" || received["prompt"] != "calm piano" {
		t.Errorf("upstream body = %v", received)
	}
	var result struct {
		Data []struct {
			B64JSON string `json:"b64_json"`
			Format  string `json:"format"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &result); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(result.Data) != 1 || result.Data[0].B64JSON == "" || result.Data[0].Format != "mp3" {
		t.Errorf("music response = %s", body)
	}
}

func TestMusicGenerationsRequiresPromptAndConfiguredProvider(t *testing.T) {
	ts := newSpecialtyServer(t, "providers: []\n")
	status, body := postJSON(t, ts.URL+"/v1/music/generations", `{"model":"elevenlabs/music_v1"}`)
	if status != http.StatusBadRequest || !strings.Contains(body, "prompt is required") {
		t.Errorf("missing prompt: %d %s", status, body)
	}
	status, body = postJSON(t, ts.URL+"/v1/music/generations", `{"model":"elevenlabs/music_v1","prompt":"x"}`)
	if status != http.StatusBadRequest || !strings.Contains(body, "No music-capable provider") {
		t.Errorf("no provider: %d %s", status, body)
	}
}

func TestOCRRouteDispatchesMistral(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]interface{}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		if body["model"] != "mistral-ocr-latest" {
			t.Errorf("ocr model = %v", body["model"])
		}
		if _, ok := body["document_url"]; !ok {
			t.Errorf("document was not forwarded: %v", body)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"pages":[{"index":0,"markdown":"# scanned"}],"model":"mistral-ocr-latest"}`))
	}))
	defer upstream.Close()
	overrideFamilyEndpoint(t, "mistral", "ocr", upstream.URL)

	ts := newSpecialtyServer(t, "providers:\n  - id: mistral\n    api_key: mistral-key\n")
	status, body := postJSON(t, ts.URL+"/v1/ocr",
		`{"model":"mistral/mistral-ocr-latest","document":{"document_url":"https://x/doc.pdf"}}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d body = %s", status, body)
	}
	if !strings.Contains(body, "# scanned") {
		t.Errorf("ocr body = %s", body)
	}
}

func TestOCRRouteUsesConfiguredResourceEndpoint(t *testing.T) {
	// Azure's registry entry intentionally has no base URL; the resource
	// endpoint comes from the configured provider.
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, ":analyze") {
			w.Header().Set("Operation-Location", "http://"+r.Host+"/operations/1")
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"succeeded","analyzeResult":{"content":"azure text","pages":[{}]}}`))
	})
	resource := httptest.NewServer(mux)
	defer resource.Close()

	ts := newSpecialtyServer(t, "providers:\n  - id: azure-document-intelligence\n    api_key: azure-key\n    base_url: "+resource.URL+"\n")
	status, body := postJSON(t, ts.URL+"/v1/ocr",
		`{"model":"azure-document-intelligence/prebuilt-read","document":{"document_url":"https://x/doc.pdf"}}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d body = %s", status, body)
	}
	if !strings.Contains(body, "azure text") {
		t.Errorf("azure OCR body = %s", body)
	}
}

func TestImageUpscaleRouteDispatchesStability(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/v2beta/stable-image/upscale/fast") {
			t.Errorf("upscale path = %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"image":"dXBzY2FsZWQ="}`))
	}))
	defer upstream.Close()
	overrideFamilyEndpoint(t, "stability-ai", "upscale", upstream.URL)

	png := base64.StdEncoding.EncodeToString([]byte("png-bytes"))
	ts := newSpecialtyServer(t, "providers:\n  - id: stability-ai\n    api_key: stability-key\n")
	status, body := postJSON(t, ts.URL+"/v1/images/upscale",
		`{"model":"stability-ai/fast","image":"data:image/png;base64,`+png+`","factor":2}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d body = %s", status, body)
	}
	var result struct {
		Data []struct {
			B64JSON string `json:"b64_json"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &result); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(result.Data) != 1 || result.Data[0].B64JSON != "dXBzY2FsZWQ=" {
		t.Errorf("upscale body = %s", body)
	}
}

func TestUpscaleRouteRejectsUnimplementedProtocol(t *testing.T) {
	ts := newSpecialtyServer(t, "providers:\n  - id: adobe-firefly\n    api_key: cookie-blob\n")
	status, body := postJSON(t, ts.URL+"/v1/images/upscale",
		`{"model":"adobe-firefly/topaz","image":"data:image/png;base64,AAAA"}`)
	if status != http.StatusBadRequest || !strings.Contains(body, "adobe-firefly-upscale") {
		t.Errorf("adobe upscale: %d %s", status, body)
	}
}

func TestVoicesAndSoundGenerationProxyElevenLabs(t *testing.T) {
	var voicesPath, voicesQuery string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("xi-api-key") != "eleven-key" {
			t.Errorf("eleven auth = %q", r.Header.Get("xi-api-key"))
		}
		switch {
		case r.URL.Path == "/voices":
			voicesPath, voicesQuery = r.URL.Path, r.URL.RawQuery
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"voices":[{"voice_id":"v1"}]}`))
		case r.URL.Path == "/sound-generation":
			var body map[string]interface{}
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
			if body["model_id"] != "eleven_text_to_sound_v2" {
				t.Errorf("sound default model = %v", body["model_id"])
			}
			w.Header().Set("Content-Type", "audio/mpeg")
			_, _ = w.Write([]byte("sound-bytes"))
		default:
			t.Errorf("unexpected elevenlabs path %s", r.URL.Path)
		}
	}))
	defer upstream.Close()
	overrideFamilyEndpoint(t, "elevenlabs", "audio", upstream.URL+"/text-to-speech")

	ts := newSpecialtyServer(t, "providers:\n  - id: elevenlabs\n    api_key: eleven-key\n")
	resp, err := http.Get(ts.URL + "/v1/voices?page_size=5")
	if err != nil {
		t.Fatalf("get voices: %v", err)
	}
	voicesRaw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(voicesRaw), "v1") {
		t.Errorf("voices: %d %s", resp.StatusCode, voicesRaw)
	}
	if voicesPath != "/voices" || voicesQuery != "page_size=5" {
		t.Errorf("voices proxied to %s?%s", voicesPath, voicesQuery)
	}

	status, body := postJSON(t, ts.URL+"/v1/sound-generation", `{"text":"rain"}`)
	if status != http.StatusOK || body != "sound-bytes" {
		t.Errorf("sound-generation: %d %q", status, body)
	}
}

func TestVoicesRequiresElevenLabsConnection(t *testing.T) {
	ts := newSpecialtyServer(t, "providers: []\n")
	resp, err := http.Get(ts.URL + "/v1/voices")
	if err != nil {
		t.Fatalf("get voices: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(raw), "ElevenLabs connection") {
		t.Errorf("voices without provider: %d %s", resp.StatusCode, raw)
	}
}
