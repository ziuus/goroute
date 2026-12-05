package proxy

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image/jpeg"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ─── modality-bridge video drill-down producer ───────────────────────────────
//
// OmniRoute exposes exactly one HTTP producer of drill-down records:
// POST /api/modality-bridge/video/drilldown
// (src/app/api/modality-bridge/video/drilldown/route.ts). It is authenticated as
// an internal loopback broker request — `x-omniroute-peer-locality: loopback`
// plus the process-local `x-omniroute-video-bridge-broker` token, and the
// principal from `x-omniroute-video-bridge-principal`
// (src/lib/guardrails/videoBridgeBrokerAuth.ts:56-88). The route stores the
// frames in its own module-scoped VideoDrilldownCache (route.ts:142) keyed by
// (principal, sessionId, videoRef), and the same route serves reads and
// session deletes.
//
// The consumer at /v1/video-bridge/drilldown reads opaque handles minted by
// VideoDrilldownLifecycle, which is only produced inside the chat guardrail
// pipeline (`videoBridge.ts:248` → `videoBridgeDrilldownAdapter.ts:43-44`
// `lifecycle.produce(...)`). That path has no HTTP entry point and its cache is
// a different instance from the broker route's, so a record stored here is not
// addressable as a consumer handle — the same separation OmniRoute has. See
// docs/omniroute-parity-notes.md for the source citations.

const (
	videoBridgeBrokerHeader    = "x-omniroute-video-bridge-broker"
	videoBridgeLocalityHeader  = "x-omniroute-peer-locality"
	videoBridgePrincipalHeader = "x-omniroute-video-bridge-principal"
	videoBridgeDrilldownPath   = "/api/modality-bridge/video/drilldown"

	videoDrilldownMaxFrameBytes = 4 * 1024 * 1024
	videoDrilldownMaxEntryBytes = 32 * 1024 * 1024
	videoDrilldownMaxDuration   = 600
	videoDrilldownMaxDimension  = 8192
	videoDrilldownTTL           = 10 * time.Minute
	videoDrilldownMaxEntries    = 64
)

type modalityDrilldownFrame struct {
	Data    []byte
	Height  int
	Width   int
	Seconds float64
	DataURI string
}

type modalityDrilldownEntry struct {
	Derivation   map[string]any
	Duration     float64
	ExpiresAt    time.Time
	Frames       []modalityDrilldownFrame
	PrincipalKey string
	SessionKey   string
}

type modalityDrilldownStore struct {
	mu      sync.Mutex
	entries map[string]*modalityDrilldownEntry
	order   []string
}

func newModalityDrilldownStore() *modalityDrilldownStore {
	return &modalityDrilldownStore{entries: map[string]*modalityDrilldownEntry{}}
}

func newVideoBridgeBrokerToken() string {
	var b [24]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("vbt-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

// VideoBridgeBrokerToken is the process-local token the drill-down producer
// requires, mirroring OmniRoute's per-process broker token
// (videoBridgeBrokerAuth.ts:19-28).
func (s *Server) VideoBridgeBrokerToken() string { return s.videoBridgeToken }

func drilldownDigest(parts ...string) string {
	h := sha256.New()
	for _, part := range parts {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func updateVideoHashPart(h interface{ Write([]byte) (int, error) }, value []byte) {
	h.Write([]byte(strconv.Itoa(len(value))))
	h.Write([]byte(":"))
	h.Write(value)
}

func canonicalOpaqueID(value string, max int) bool {
	if value == "" || len(value) > max || strings.TrimSpace(value) != value {
		return false
	}
	return true
}

func derivationToken(value string) bool {
	if len(value) < 1 || len(value) > 64 {
		return false
	}
	for i, r := range value {
		alnum := r >= '0' && r <= '9' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z'
		if i == 0 && !alnum {
			return false
		}
		if !alnum && r != '.' && r != '_' && r != '/' && r != '-' {
			return false
		}
	}
	return true
}

func isSha256ID(value string) bool {
	if len(value) != 71 || !strings.HasPrefix(value, "sha256:") {
		return false
	}
	for _, r := range value[7:] {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}

func canonicalNonNegative(value string) (float64, bool) {
	if value == "" || len(value) > 64 || strings.TrimSpace(value) != value {
		return 0, false
	}
	parsed, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) || parsed < 0 {
		return 0, false
	}
	return parsed, true
}

func canonicalFrameCount(value string) (int, bool) {
	if len(value) < 1 || len(value) > 2 {
		return 0, false
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return 0, false
		}
	}
	parsed, err := strconv.Atoi(value)
	if err != nil || parsed < 1 || parsed > 16 {
		return 0, false
	}
	return parsed, true
}

// resolveVideoBridgePrincipal is OmniRoute's resolveVideoBridgeDrilldownPrincipal:
// a loopback peer with the broker token, plus an optional printable principal id.
func (s *Server) resolveVideoBridgePrincipal(r *http.Request) (string, bool) {
	if !strings.EqualFold(strings.TrimSpace(r.Header.Get(videoBridgeLocalityHeader)), "loopback") {
		return "", false
	}
	token := strings.TrimSpace(r.Header.Get(videoBridgeBrokerHeader))
	expected := s.videoBridgeToken
	if token == "" || len(token) != len(expected) {
		return "", false
	}
	diff := 0
	for i := 0; i < len(token); i++ {
		diff |= int(token[i] ^ expected[i])
	}
	if diff != 0 {
		return "", false
	}
	principal := r.Header.Get(videoBridgePrincipalHeader)
	if principal == "" || len(principal) > 256 {
		return "", false
	}
	for _, r := range principal {
		if r < 0x21 || r > 0x7e {
			return "", false
		}
	}
	return principal, true
}

type videoDrilldownBody struct {
	Derivation struct {
		ParentContentHash string `json:"parentContentHash"`
		Policy            string `json:"policy"`
		Version           string `json:"version"`
	} `json:"derivation"`
	DurationSeconds float64 `json:"durationSeconds"`
	Frames          []struct {
		DataURI          string  `json:"dataUri"`
		TimestampSeconds float64 `json:"timestampSeconds"`
	} `json:"frames"`
	SessionID string `json:"sessionId"`
	VideoRef  string `json:"videoRef"`
}

func decodeCanonicalJPEGFrame(dataURI string) ([]byte, int, int, bool) {
	const prefix = "data:image/jpeg;base64,"
	if !strings.HasPrefix(dataURI, prefix) {
		return nil, 0, 0, false
	}
	encoded := dataURI[len(prefix):]
	if encoded == "" || len(dataURI) > len(prefix)+((videoDrilldownMaxFrameBytes+2)/3)*4 {
		return nil, 0, 0, false
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		data, err = base64.RawStdEncoding.DecodeString(encoded)
		if err != nil {
			return nil, 0, 0, false
		}
	}
	if len(data) < 4 || len(data) > videoDrilldownMaxFrameBytes {
		return nil, 0, 0, false
	}
	if data[0] != 0xff || data[1] != 0xd8 || data[len(data)-2] != 0xff || data[len(data)-1] != 0xd9 {
		return nil, 0, 0, false
	}
	config, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, 0, 0, false
	}
	if config.Width < 1 || config.Height < 1 ||
		config.Width > videoDrilldownMaxDimension || config.Height > videoDrilldownMaxDimension {
		return nil, 0, 0, false
	}
	return data, config.Width, config.Height, true
}

func (s *Server) handleModalityVideoDrilldown(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.resolveVideoBridgePrincipal(r)
	if !ok {
		compatError(w, http.StatusForbidden, "This endpoint requires an authenticated internal loopback request")
		return
	}
	query := r.URL.Query()
	principalKey := drilldownDigest(principal)

	switch r.Method {
	case http.MethodGet:
		allowed := map[string]bool{"start": true, "end": true, "frames": true, "sessionId": true, "videoRef": true}
		for name := range query {
			if !allowed[name] {
				compatError(w, http.StatusBadRequest, "Invalid Video Bridge drill-down query")
				return
			}
		}
		sessionID := query.Get("sessionId")
		videoRef := query.Get("videoRef")
		if !canonicalOpaqueID(sessionID, 128) || !canonicalOpaqueID(videoRef, 4096) {
			compatError(w, http.StatusBadRequest, "Invalid Video Bridge drill-down query")
			return
		}
		start := 0.0
		end := math.Inf(1)
		if values, present := query["start"]; present {
			if len(values) > 1 {
				compatError(w, http.StatusBadRequest, "Invalid Video Bridge drill-down query")
				return
			}
			value, ok := canonicalNonNegative(values[0])
			if !ok {
				compatError(w, http.StatusBadRequest, "Invalid Video Bridge drill-down query")
				return
			}
			start = value
		}
		if values, present := query["end"]; present {
			if len(values) > 1 {
				compatError(w, http.StatusBadRequest, "Invalid Video Bridge drill-down query")
				return
			}
			value, ok := canonicalNonNegative(values[0])
			if !ok {
				compatError(w, http.StatusBadRequest, "Invalid Video Bridge drill-down query")
				return
			}
			end = value
		}
		frameCount := 16
		if values, present := query["frames"]; present {
			if len(values) > 1 {
				compatError(w, http.StatusBadRequest, "Invalid Video Bridge drill-down query")
				return
			}
			value, ok := canonicalFrameCount(values[0])
			if !ok {
				compatError(w, http.StatusBadRequest, "Invalid Video Bridge drill-down query")
				return
			}
			frameCount = value
		}

		key := drilldownDigest(principalKey, sessionID, videoRef)
		s.videoDrilldown.mu.Lock()
		entry := s.videoDrilldown.entries[key]
		if entry != nil && entry.ExpiresAt.Before(time.Now()) {
			delete(s.videoDrilldown.entries, key)
			entry = nil
		}
		var frames []modalityDrilldownFrame
		var duration float64
		var derivation map[string]any
		if entry != nil {
			duration = entry.Duration
			derivationCopy := make(map[string]any, len(entry.Derivation))
			for k, v := range entry.Derivation {
				derivationCopy[k] = v
			}
			derivation = derivationCopy
			frames = append(frames, entry.Frames...)
		}
		s.videoDrilldown.mu.Unlock()
		if entry == nil {
			compatError(w, http.StatusNotFound, "Video Bridge drill-down result was not found")
			return
		}
		focusStart := start
		focusEnd := end
		if math.IsInf(focusEnd, 1) {
			focusEnd = duration
		}
		focusStart = math.Max(0, focusStart)
		focusEnd = math.Min(duration, focusEnd)
		if focusStart > focusEnd {
			compatError(w, http.StatusNotFound, "Video Bridge drill-down result was not found")
			return
		}
		hasFocus := query.Has("start") || query.Has("end")
		out := make([]map[string]any, 0, len(frames))
		for _, frame := range frames {
			if hasFocus && (frame.Seconds < focusStart || frame.Seconds > focusEnd) {
				continue
			}
			out = append(out, map[string]any{
				"dataUri":          frame.DataURI,
				"height":           frame.Height,
				"timestampSeconds": frame.Seconds,
				"width":            frame.Width,
			})
			if len(out) >= frameCount {
				break
			}
		}
		if len(out) == 0 {
			compatError(w, http.StatusNotFound, "Video Bridge drill-down result was not found")
			return
		}
		body := map[string]any{
			"derivation":      derivation,
			"durationSeconds": duration,
			"frames":          out,
		}
		if hasFocus {
			body["focusWindow"] = map[string]any{"startSeconds": focusStart, "endSeconds": focusEnd}
		}
		w.Header().Set("Cache-Control", "no-store")
		compatJSON(w, http.StatusOK, body)
		return
	case http.MethodDelete:
		allowed := map[string]bool{"sessionId": true}
		for name := range query {
			if !allowed[name] {
				compatError(w, http.StatusBadRequest, "A canonical sessionId is required")
				return
			}
		}
		sessionID := query.Get("sessionId")
		if !canonicalOpaqueID(sessionID, 128) {
			compatError(w, http.StatusBadRequest, "A canonical sessionId is required")
			return
		}
		sessionKey := drilldownDigest(principalKey, sessionID)
		removed := 0
		s.videoDrilldown.mu.Lock()
		for key, entry := range s.videoDrilldown.entries {
			if entry.PrincipalKey == principalKey && entry.SessionKey == sessionKey {
				delete(s.videoDrilldown.entries, key)
				removed++
			}
		}
		s.videoDrilldown.mu.Unlock()
		compatJSON(w, http.StatusOK, map[string]any{"removed": removed})
		return
	case http.MethodPost:
	default:
		compatError(w, http.StatusMethodNotAllowed, "Invalid Video Bridge drill-down method")
		return
	}

	if !strings.EqualFold(strings.TrimSpace(r.Header.Get("Content-Type")), "application/json") {
		compatError(w, http.StatusBadRequest, "Video Bridge drill-down requires application/json")
		return
	}
	if r.ContentLength > int64(videoDrilldownMaxBodyBytes()) {
		compatError(w, http.StatusRequestEntityTooLarge, "Video Bridge drill-down payload is too large")
		return
	}
	limited := http.MaxBytesReader(w, r.Body, int64(videoDrilldownMaxBodyBytes()))
	decoder := json.NewDecoder(limited)
	decoder.DisallowUnknownFields()
	var body videoDrilldownBody
	if err := decoder.Decode(&body); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			compatError(w, http.StatusRequestEntityTooLarge, "Video Bridge drill-down payload is too large")
			return
		}
		compatError(w, http.StatusBadRequest, "Video Bridge drill-down payload is invalid")
		return
	}
	if _, err := decoder.Token(); err != io.EOF {
		compatError(w, http.StatusBadRequest, "Video Bridge drill-down payload is invalid")
		return
	}
	if !canonicalOpaqueID(body.SessionID, 128) || !canonicalOpaqueID(body.VideoRef, 4096) ||
		!isSha256ID(body.Derivation.ParentContentHash) ||
		!derivationToken(body.Derivation.Policy) || !derivationToken(body.Derivation.Version) ||
		!(body.DurationSeconds > 0) || body.DurationSeconds > videoDrilldownMaxDuration ||
		len(body.Frames) < 1 || len(body.Frames) > 16 {
		compatError(w, http.StatusBadRequest, "Video Bridge drill-down payload is invalid")
		return
	}
	storedFrames := make([]modalityDrilldownFrame, 0, len(body.Frames))
	width, height := 0, 0
	totalBytes := 0
	for _, frame := range body.Frames {
		if math.IsNaN(frame.TimestampSeconds) || math.IsInf(frame.TimestampSeconds, 0) ||
			frame.TimestampSeconds < 0 || frame.TimestampSeconds > body.DurationSeconds {
			compatError(w, http.StatusBadRequest, "Video Bridge drill-down payload is invalid")
			return
		}
		data, frameWidth, frameHeight, ok := decodeCanonicalJPEGFrame(frame.DataURI)
		if !ok {
			compatError(w, http.StatusBadRequest, "Video Bridge drill-down payload is invalid")
			return
		}
		if width != 0 && (width != frameWidth || height != frameHeight) {
			compatError(w, http.StatusBadRequest, "Video Bridge drill-down payload is invalid")
			return
		}
		width, height = frameWidth, frameHeight
		totalBytes += len(data)
		if totalBytes > videoDrilldownMaxEntryBytes {
			compatError(w, http.StatusBadRequest, "Video Bridge drill-down payload is invalid")
			return
		}
		storedFrames = append(storedFrames, modalityDrilldownFrame{
			Data: data, Height: frameHeight, Width: frameWidth, Seconds: frame.TimestampSeconds, DataURI: frame.DataURI,
		})
	}
	sort.SliceStable(storedFrames, func(i, j int) bool { return storedFrames[i].Seconds < storedFrames[j].Seconds })

	hash := sha256.New()
	for _, part := range []string{
		"video-drilldown/v1",
		body.Derivation.ParentContentHash,
		body.Derivation.Policy,
		body.Derivation.Version,
		strconv.FormatFloat(body.DurationSeconds, 'f', -1, 64),
	} {
		updateVideoHashPart(hash, []byte(part))
	}
	for _, frame := range storedFrames {
		updateVideoHashPart(hash, []byte(strconv.FormatFloat(frame.Seconds, 'f', -1, 64)))
		updateVideoHashPart(hash, []byte(strconv.Itoa(frame.Width)+"x"+strconv.Itoa(frame.Height)))
		updateVideoHashPart(hash, frame.Data)
	}
	reference := sha256.Sum256([]byte(body.VideoRef))
	derivation := map[string]any{
		"contentHash": "sha256:" + hex.EncodeToString(hash.Sum(nil)),
		"createdAt":   time.Now().UnixMilli(),
		"format":      "image/jpeg",
		"parent": map[string]any{
			"contentHash":   body.Derivation.ParentContentHash,
			"referenceHash": "sha256:" + hex.EncodeToString(reference[:]),
		},
		"policy":     body.Derivation.Policy,
		"resolution": map[string]any{"height": height, "width": width},
		"version":    body.Derivation.Version,
	}

	principalKey = drilldownDigest(principal)
	sessionKey := drilldownDigest(principalKey, body.SessionID)
	key := drilldownDigest(principalKey, body.SessionID, body.VideoRef)
	s.videoDrilldown.mu.Lock()
	delete(s.videoDrilldown.entries, key)
	s.videoDrilldown.entries[key] = &modalityDrilldownEntry{
		Derivation:   derivation,
		Duration:     body.DurationSeconds,
		ExpiresAt:    time.Now().Add(videoDrilldownTTL),
		Frames:       storedFrames,
		PrincipalKey: principalKey,
		SessionKey:   sessionKey,
	}
	s.videoDrilldown.order = append(s.videoDrilldown.order, key)
	for len(s.videoDrilldown.entries) > videoDrilldownMaxEntries {
		oldest := s.videoDrilldown.order[0]
		s.videoDrilldown.order = s.videoDrilldown.order[1:]
		if oldest != key {
			delete(s.videoDrilldown.entries, oldest)
		}
	}
	s.videoDrilldown.mu.Unlock()

	w.Header().Set("Cache-Control", "no-store")
	compatJSON(w, http.StatusCreated, map[string]any{"stored": true})
}

func videoDrilldownMaxBodyBytes() int {
	return (videoDrilldownMaxEntryBytes/3)*4 + 64*1024
}
