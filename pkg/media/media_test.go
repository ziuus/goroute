package media

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func fastPoll(t *testing.T) {
	t.Helper()
	oldInterval, oldTimeout := pollInterval, pollTimeout
	pollInterval, pollTimeout = time.Millisecond, 5*time.Second
	t.Cleanup(func() { pollInterval, pollTimeout = oldInterval, oldTimeout })
}

func TestOpenAIImageGeneration(t *testing.T) {
	var gotPath, gotAuth string
	var gotBody map[string]interface{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth = r.URL.Path, r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"created":123,"data":[{"url":"https://img.example/a.png","revised_prompt":"a cat"}]}`))
	}))
	defer srv.Close()

	res, err := DoImage(context.Background(), ImageSpec{
		ProviderID: "openai", BaseURL: srv.URL + "/v1/images/generations",
		Format: "openai", AuthHeader: "bearer",
	}, "sk-test", ImageRequest{Model: "gpt-image-1", Prompt: "a cat", Size: "1024x1024", N: 2})
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/v1/images/generations" || gotAuth != "Bearer sk-test" {
		t.Errorf("path=%q auth=%q", gotPath, gotAuth)
	}
	if gotBody["prompt"] != "a cat" || gotBody["model"] != "gpt-image-1" || gotBody["n"] != float64(2) {
		t.Errorf("body = %v", gotBody)
	}
	if res.Created != 123 || len(res.Data) != 1 || res.Data[0].URL != "https://img.example/a.png" {
		t.Fatalf("result = %+v", res)
	}
}

func TestImageUpstreamErrorRelayed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"invalid api key"}}`))
	}))
	defer srv.Close()

	_, err := DoImage(context.Background(), ImageSpec{
		ProviderID: "openai", BaseURL: srv.URL, Format: "openai", AuthHeader: "bearer",
	}, "bad", ImageRequest{Prompt: "x"})
	var upstream *UpstreamError
	if !errors.As(err, &upstream) {
		t.Fatalf("expected UpstreamError, got %v", err)
	}
	if upstream.StatusCode != 401 || !strings.Contains(string(upstream.Body), "invalid api key") {
		t.Fatalf("upstream = %+v body=%s", upstream, upstream.Body)
	}
}

func TestBlackForestLabsAsyncPoll(t *testing.T) {
	fastPoll(t)
	var polls int
	var gotKey string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("x-key")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/flux-pro-1.1":
			_, _ = w.Write([]byte(`{"id":"job1","polling_url":"` + "http://" + r.Host + `/poll/job1"}`))
		case r.URL.Path == "/poll/job1":
			polls++
			if polls < 2 {
				_, _ = w.Write([]byte(`{"status":"Pending"}`))
				return
			}
			_, _ = w.Write([]byte(`{"status":"Ready","result":{"sample":"https://bfl.example/out.png"}}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()

	res, err := DoImage(context.Background(), ImageSpec{
		ProviderID: "black-forest-labs", BaseURL: srv.URL, Format: "black-forest-labs", AuthHeader: "x-key",
	}, "bfl-key", ImageRequest{Model: "flux-pro-1.1", Prompt: "a fox", Size: "1024x768"})
	if err != nil {
		t.Fatal(err)
	}
	if gotKey != "bfl-key" {
		t.Errorf("x-key = %q", gotKey)
	}
	if polls != 2 || len(res.Data) != 1 || res.Data[0].URL != "https://bfl.example/out.png" {
		t.Fatalf("polls=%d result=%+v", polls, res)
	}
}

func TestStabilityBinaryResponse(t *testing.T) {
	var gotAccept, gotCT string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAccept, gotCT = r.Header.Get("Accept"), r.Header.Get("Content-Type")
		if r.URL.Path != "/v2beta/stable-image/generate/core" {
			t.Errorf("path = %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("PNGDATA"))
	}))
	defer srv.Close()

	res, err := DoImage(context.Background(), ImageSpec{
		ProviderID: "stability-ai", BaseURL: srv.URL, Format: "stability-ai", AuthHeader: "bearer",
	}, "sk", ImageRequest{Prompt: "a tree"})
	if err != nil {
		t.Fatal(err)
	}
	if gotAccept != "image/*" || !strings.HasPrefix(gotCT, "multipart/form-data") {
		t.Errorf("accept=%q content-type=%q", gotAccept, gotCT)
	}
	if len(res.Data) != 1 || res.Data[0].B64JSON != base64.StdEncoding.EncodeToString([]byte("PNGDATA")) {
		t.Fatalf("result = %+v", res)
	}
}

func TestImageEditForwardsMultipart(t *testing.T) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	_ = w.WriteField("model", "gpt-image-1")
	fw, _ := w.CreateFormFile("image", "in.png")
	_, _ = fw.Write([]byte("png-bytes"))
	w.Close()
	body := buf.Bytes()

	var gotPath, gotCT string
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		gotPath, gotCT = r.URL.Path, r.Header.Get("Content-Type")
		raw, _ := io.ReadAll(r.Body)
		if !bytes.Equal(raw, body) {
			t.Errorf("body was re-encoded")
		}
		_, _ = rw.Write([]byte(`{"data":[{"b64_json":"ZWRpdA=="}]}`))
	}))
	defer srv.Close()

	res, err := DoImageEdit(context.Background(), ImageSpec{
		ProviderID: "openai", BaseURL: srv.URL + "/v1/images/generations", Format: "openai", AuthHeader: "bearer",
	}, "sk", w.FormDataContentType(), body)
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/v1/images/edits" || !strings.HasPrefix(gotCT, "multipart/form-data") {
		t.Errorf("path=%q ct=%q", gotPath, gotCT)
	}
	if len(res.Data) != 1 || res.Data[0].B64JSON != "ZWRpdA==" {
		t.Fatalf("result = %+v", res)
	}
}

func TestXaiVideoCreateAndPoll(t *testing.T) {
	fastPoll(t)
	var polls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/videos":
			var body map[string]interface{}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["prompt"] != "a wave" || body["model"] != "grok-imagine-video" {
				t.Errorf("body = %v", body)
			}
			_, _ = w.Write([]byte(`{"request_id":"req-1"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/videos/req-1":
			polls++
			if polls < 2 {
				_, _ = w.Write([]byte(`{"status":"pending"}`))
				return
			}
			_, _ = w.Write([]byte(`{"status":"done","video":{"url":"https://vid.example/out.mp4"}}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()

	res, err := DoVideo(context.Background(), VideoSpec{
		ProviderID: "xai", BaseURL: srv.URL + "/videos", Format: "xai-video", AuthHeader: "bearer",
	}, "xai-key", VideoRequest{Model: "grok-imagine-video", Prompt: "a wave"})
	if err != nil {
		t.Fatal(err)
	}
	if polls != 2 || len(res.Data) != 1 || res.Data[0].URL != "https://vid.example/out.mp4" {
		t.Fatalf("polls=%d result=%+v", polls, res)
	}
}

func TestRunwayCreateAndPoll(t *testing.T) {
	fastPoll(t)
	var gotVersion string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotVersion = r.Header.Get("X-Runway-Version")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/text_to_video":
			_, _ = w.Write([]byte(`{"id":"task-9"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/tasks/task-9":
			_, _ = w.Write([]byte(`{"status":"SUCCEEDED","output":["https://runway.example/out.mp4"]}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()

	res, err := DoVideo(context.Background(), VideoSpec{
		ProviderID: "runwayml", BaseURL: srv.URL, Format: "runwayml", AuthHeader: "Authorization",
	}, "rw-key", VideoRequest{Model: "gen4_turbo", Prompt: "a city"})
	if err != nil {
		t.Fatal(err)
	}
	if gotVersion != "2024-11-06" {
		t.Errorf("X-Runway-Version = %q", gotVersion)
	}
	if len(res.Data) != 1 || res.Data[0].URL != "https://runway.example/out.mp4" {
		t.Fatalf("result = %+v", res)
	}
}

func TestVideoUpstreamErrorRelayed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":"not authorized"}`))
	}))
	defer srv.Close()

	_, err := DoVideo(context.Background(), VideoSpec{
		ProviderID: "runwayml", BaseURL: srv.URL, Format: "runwayml", AuthHeader: "Authorization",
	}, "bad", VideoRequest{Model: "gen4_turbo", Prompt: "x"})
	var upstream *UpstreamError
	if !errors.As(err, &upstream) {
		t.Fatalf("expected UpstreamError, got %v", err)
	}
	if upstream.StatusCode != 403 || !strings.Contains(string(upstream.Body), "not authorized") {
		t.Fatalf("upstream = %+v body=%s", upstream, upstream.Body)
	}
}

func TestUnsupportedFormatRejected(t *testing.T) {
	_, err := DoImage(context.Background(), ImageSpec{ProviderID: "x", BaseURL: "https://example.invalid", Format: "comfyui"}, "k", ImageRequest{Prompt: "p"})
	if err == nil {
		t.Fatal("expected unsupported format error")
	}
}
