package proxy

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func jpegFrameDataURI(t *testing.T, width, height int) string {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for x := 0; x < width; x++ {
		for y := 0; y < height; y++ {
			img.Set(x, y, color.RGBA{R: uint8(20 + x), G: uint8(40 + y), B: 90, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
}

func videoBridgeHeaders(srv *Server) map[string]string {
	return map[string]string{
		"x-omniroute-peer-locality":          "loopback",
		"x-omniroute-video-bridge-broker":    srv.VideoBridgeBrokerToken(),
		"x-omniroute-video-bridge-principal": "principal_1",
		"Content-Type":                       "application/json",
	}
}

func drilldownBody(sessionID, videoRef string, duration float64, frames string) string {
	return fmt.Sprintf(`{"derivation":{"parentContentHash":"sha256:%s","policy":"video-frame-sample/v1","version":"1"},`+
		`"durationSeconds":%s,"sessionId":%q,"videoRef":%q,"frames":%s}`,
		strings.Repeat("a", 64), strconv.FormatFloat(duration, 'f', -1, 64), sessionID, videoRef, frames)
}

// The only HTTP producer of drill-down records OmniRoute exposes is
// POST /api/modality-bridge/video/drilldown, guarded by loopback locality plus
// the process broker token. This covers auth, validation, the 201 create, the
// windowed/paged read and the session delete.
func TestVideoBridgeDrilldownProducerParity(t *testing.T) {
	srv, ts := newCompatServer(t, compatTwoKeysYAML)
	path := ts.URL + "/api/modality-bridge/video/drilldown"
	headers := videoBridgeHeaders(srv)
	first := jpegFrameDataURI(t, 8, 6)
	second := jpegFrameDataURI(t, 8, 6)
	otherResolution := jpegFrameDataURI(t, 9, 6)
	frames := func(entries ...string) string { return "[" + strings.Join(entries, ",") + "]" }
	frame := func(uri string, seconds float64) string {
		return fmt.Sprintf(`{"dataUri":%q,"timestampSeconds":%s}`, uri, strconv.FormatFloat(seconds, 'f', -1, 64))
	}

	// Auth: missing loopback locality, missing/incorrect token and missing
	// principal are all 403 before the body is read.
	body := drilldownBody("sess_1", "https://example.com/v.mp4", 10, frames(frame(first, 1), frame(second, 2)))
	if status, _ := compatDo(t, http.MethodPost, path, strings.NewReader(body),
		map[string]string{"Content-Type": "application/json"}); status != http.StatusForbidden {
		t.Errorf("no auth = %d", status)
	}
	wrongToken := map[string]string{}
	for key, value := range headers {
		wrongToken[key] = value
	}
	wrongToken["x-omniroute-video-bridge-broker"] = "wrong"
	if status, _ := compatDo(t, http.MethodPost, path, strings.NewReader(body), wrongToken); status != http.StatusForbidden {
		t.Errorf("bad token = %d", status)
	}
	noPrincipal := map[string]string{}
	for key, value := range headers {
		noPrincipal[key] = value
	}
	delete(noPrincipal, "x-omniroute-video-bridge-principal")
	if status, _ := compatDo(t, http.MethodPost, path, strings.NewReader(body), noPrincipal); status != http.StatusForbidden {
		t.Errorf("no principal = %d", status)
	}

	// Validation failures never reach the store.
	for _, invalid := range []string{
		`not-json`,
		drilldownBody("sess_1", "ref", 10, `[]`),
		drilldownBody("sess_1", "ref", 0, frames(frame(first, 0))),
		drilldownBody("sess_1", "ref", 10, frames(frame(first, 11))),
		drilldownBody("sess_1", "ref", 10, frames(frame(first, 1), frame(otherResolution, 2))),
		drilldownBody("sess_1", "ref", 10, frames(frame("data:image/png;base64,AAAA", 1))),
		drilldownBody("sess_1", " ref", 10, frames(frame(first, 1))),
		drilldownBody("sess_1", "ref", 10, frames(frame(first, 1)))[:20] + `,"extra":1}`,
		`{"derivation":{"parentContentHash":"sha256:zz","policy":"p","version":"1"},"durationSeconds":10,"frames":[],"sessionId":"s","videoRef":"r"}`,
	} {
		if status, _ := compatDo(t, http.MethodPost, path, strings.NewReader(invalid), headers); status != http.StatusBadRequest {
			t.Errorf("invalid body %.60s = %d", invalid, status)
		}
	}
	if status, _ := compatDo(t, http.MethodPost, path, strings.NewReader(`{}`),
		map[string]string{"x-omniroute-peer-locality": "loopback",
			"x-omniroute-video-bridge-broker":    srv.VideoBridgeBrokerToken(),
			"x-omniroute-video-bridge-principal": "principal_1"}); status != http.StatusBadRequest {
		t.Errorf("wrong content type = %d", status)
	}
	// The declared-length ceiling is 413 before any read.
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	request.ContentLength = int64(videoDrilldownMaxBodyBytes()) + 1
	srv.mux.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized payload = %d", recorder.Code)
	}

	// Create: 201 {stored:true}.
	status, response := compatDo(t, http.MethodPost, path, strings.NewReader(body), headers)
	if status != http.StatusCreated || !strings.Contains(response, `"stored":true`) {
		t.Fatalf("create = %d %s", status, response)
	}

	// Read: both frames in timestamp order with the derivation metadata.
	read := path + "?sessionId=sess_1&videoRef=" + "https%3A%2F%2Fexample.com%2Fv.mp4"
	status, response = compatDo(t, http.MethodGet, read, nil, headers)
	if status != http.StatusOK {
		t.Fatalf("read = %d %s", status, response)
	}
	var result struct {
		Derivation struct {
			ContentHash string `json:"contentHash"`
			Format      string `json:"format"`
			Parent      struct {
				ContentHash   string `json:"contentHash"`
				ReferenceHash string `json:"referenceHash"`
			} `json:"parent"`
			Policy     string `json:"policy"`
			Resolution struct {
				Width  int `json:"width"`
				Height int `json:"height"`
			} `json:"resolution"`
			Version string `json:"version"`
		} `json:"derivation"`
		DurationSeconds float64 `json:"durationSeconds"`
		FocusWindow     *struct {
			StartSeconds float64 `json:"startSeconds"`
			EndSeconds   float64 `json:"endSeconds"`
		} `json:"focusWindow"`
		Frames []struct {
			DataURI          string  `json:"dataUri"`
			Height           int     `json:"height"`
			TimestampSeconds float64 `json:"timestampSeconds"`
			Width            int     `json:"width"`
		} `json:"frames"`
	}
	if err := json.Unmarshal([]byte(response), &result); err != nil {
		t.Fatalf("read body %s: %v", response, err)
	}
	if len(result.Frames) != 2 || result.Frames[0].TimestampSeconds != 1 || result.Frames[1].TimestampSeconds != 2 ||
		result.Frames[0].Width != 8 || result.Frames[0].Height != 6 || result.DurationSeconds != 10 {
		t.Errorf("read result = %+v", result)
	}
	if !strings.HasPrefix(result.Derivation.ContentHash, "sha256:") || result.Derivation.Format != "image/jpeg" ||
		result.Derivation.Policy != "video-frame-sample/v1" || result.Derivation.Version != "1" ||
		result.Derivation.Parent.ContentHash != "sha256:"+strings.Repeat("a", 64) ||
		!strings.HasPrefix(result.Derivation.Parent.ReferenceHash, "sha256:") ||
		result.Derivation.Resolution.Width != 8 || result.Derivation.Resolution.Height != 6 {
		t.Errorf("derivation = %+v", result.Derivation)
	}
	if result.FocusWindow != nil {
		t.Errorf("unexpected focus window = %+v", result.FocusWindow)
	}

	// Windowed read and page size.
	status, response = compatDo(t, http.MethodGet, read+"&start=1.5&end=2", nil, headers)
	if status != http.StatusOK || !strings.Contains(response, `"focusWindow"`) || strings.Count(response, `"dataUri"`) != 1 {
		t.Errorf("window read = %d %s", status, response)
	}
	status, response = compatDo(t, http.MethodGet, read+"&frames=1", nil, headers)
	if status != http.StatusOK || strings.Count(response, `"dataUri"`) != 1 {
		t.Errorf("paged read = %d %s", status, response)
	}
	for _, query := range []string{"&frames=17", "&frames=0", "&start=-1", "&unknown=1"} {
		if status, _ := compatDo(t, http.MethodGet, read+query, nil, headers); status != http.StatusBadRequest {
			t.Errorf("invalid query %s = %d", query, status)
		}
	}
	status, _ = compatDo(t, http.MethodGet, path+"?sessionId=sess_1&videoRef=missing", nil, headers)
	if status != http.StatusNotFound {
		t.Errorf("missing read = %d", status)
	}
	// The producer's cache is principal-bound.
	otherPrincipal := map[string]string{}
	for key, value := range headers {
		otherPrincipal[key] = value
	}
	otherPrincipal["x-omniroute-video-bridge-principal"] = "principal_2"
	if status, _ := compatDo(t, http.MethodGet, read, nil, otherPrincipal); status != http.StatusNotFound {
		t.Errorf("foreign principal read = %d", status)
	}

	// Delete by session removes the records and the read 404s afterwards.
	status, response = compatDo(t, http.MethodDelete, path+"?sessionId=sess_1", nil, headers)
	if status != http.StatusOK || !strings.Contains(response, `"removed":1`) {
		t.Fatalf("delete = %d %s", status, response)
	}
	if status, _ = compatDo(t, http.MethodGet, read, nil, headers); status != http.StatusNotFound {
		t.Errorf("read after delete = %d", status)
	}
	if status, _ = compatDo(t, http.MethodDelete, path, nil, headers); status != http.StatusBadRequest {
		t.Errorf("delete without session = %d", status)
	}

	// The consumer route keeps its own handle contract: producer records are
	// not consumer handles (OmniRoute keeps the two caches separate).
	if status, _ := compatDo(t, http.MethodGet, ts.URL+"/v1/video-bridge/drilldown?handle=v1."+strings.Repeat("A", 43), nil, selfAuth); status != http.StatusNotFound && status != http.StatusForbidden {
		t.Errorf("consumer unknown handle = %d", status)
	}
}
