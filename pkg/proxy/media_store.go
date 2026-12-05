package proxy

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/ziuus/goroute/pkg/media"
)

// Media store parity with OmniRoute's src/lib/media/mediaStore.ts and
// src/app/api/v1/media/[id]/route.ts:
//
//   - ids are `<ownerTag>__<32 hex>.<ext>` with a 16-hex owner digest (or
//     `none` for anonymous callers), so a served URL never names the key;
//   - ids are validated against the exact pattern the store generates;
//   - a caller may read only media whose owner digest matches its own id;
//     mismatches answer 404 so the route never confirms an unowned id;
//   - generated video results are downloaded and stored by the video
//     generation route (OmniRoute's media sink in the open-sse video handlers),
//     which makes create-then-read round trips possible.
var compatMediaIDPattern = regexp.MustCompile(`^([a-f0-9]{16}|none)__[a-f0-9]{32}\.[a-z0-9]{2,5}$`)

var compatMediaMimeTypes = map[string]string{
	"mp4": "video/mp4", "webm": "video/webm", "mov": "video/quicktime",
	"mp3": "audio/mpeg", "wav": "audio/wav", "png": "image/png",
	"jpg": "image/jpeg", "jpeg": "image/jpeg",
}

func compatMediaOwnerTag(keyID string) string {
	if keyID == "" {
		return "none"
	}
	sum := sha1.Sum([]byte("goroute-media-owner\x00" + keyID))
	return hex.EncodeToString(sum[:8])
}

func compatMediaExt(contentType, hint string) string {
	candidate := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(hint), "."))
	if _, ok := compatMediaMimeTypes[candidate]; ok {
		return candidate
	}
	if parsed, _, err := mime.ParseMediaType(contentType); err == nil {
		for ext, mimeType := range compatMediaMimeTypes {
			if mimeType == parsed {
				return ext
			}
		}
	}
	return "mp4"
}

func (s *Server) storeCompatMedia(ownerKeyID string, content []byte, ext string) (string, bool) {
	if len(content) == 0 {
		return "", false
	}
	state := s.compat()
	id := fmt.Sprintf("%s__%s.%s", compatMediaOwnerTag(ownerKeyID), randomHex(16), ext)
	state.mu.Lock()
	state.media[id] = compatMedia{
		Content:    content,
		MimeType:   compatMediaMimeTypes[ext],
		OwnerKeyID: ownerKeyID,
		CreatedAt:  time.Now().UTC(),
	}
	state.mu.Unlock()
	return id, true
}

func compatRequestOrigin(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if forwarded := r.Header.Get("X-Forwarded-Proto"); forwarded != "" {
		scheme = strings.TrimSpace(strings.Split(forwarded, ",")[0])
	}
	host := r.Host
	if forwarded := r.Header.Get("X-Forwarded-Host"); forwarded != "" {
		host = strings.TrimSpace(strings.Split(forwarded, ",")[0])
	}
	return scheme + "://" + host
}

// storeGeneratedVideoMedia downloads each generated video the provider returned
// and serves it from this gateway, rewriting the result URL. A download that
// fails leaves the provider's own URL in place.
func (s *Server) storeGeneratedVideoMedia(r *http.Request, credential string, result *media.VideoResult) {
	if result == nil || len(result.Data) == 0 {
		return
	}
	key := s.requestKey(r)
	ownerID := ""
	if key != nil {
		ownerID = key.ID
	}
	origin := compatRequestOrigin(r)
	client := &http.Client{Timeout: 120 * time.Second}
	for i := range result.Data {
		item := &result.Data[i]
		if !strings.HasPrefix(item.URL, "http://") && !strings.HasPrefix(item.URL, "https://") {
			continue
		}
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, item.URL, nil)
		if err != nil {
			continue
		}
		if credential != "" {
			req.Header.Set("Authorization", "Bearer "+credential)
		}
		resp, err := client.Do(req)
		if err != nil || resp.StatusCode < 200 || resp.StatusCode > 299 {
			if resp != nil {
				resp.Body.Close()
			}
			continue
		}
		content, err := io.ReadAll(io.LimitReader(resp.Body, 512<<20))
		resp.Body.Close()
		if err != nil || len(content) == 0 {
			continue
		}
		hint := item.Format
		if hint == "" {
			hint = strings.TrimPrefix(path.Ext(item.URL), ".")
		}
		ext := compatMediaExt(resp.Header.Get("Content-Type"), hint)
		id, ok := s.storeCompatMedia(ownerID, content, ext)
		if !ok {
			continue
		}
		item.URL = origin + "/api/v1/media/" + id
	}
}

func (s *Server) handleCompatMedia(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if !compatMediaIDPattern.MatchString(id) {
		compatError(w, http.StatusNotFound, "Media not found")
		return
	}
	ownerTag := id[:strings.Index(id, "__")]
	key := s.requestKey(r)
	callerTag := compatMediaOwnerTag("")
	if key != nil {
		callerTag = compatMediaOwnerTag(key.ID)
	}
	// Anonymous media belongs to anonymous callers; keyed media to its key.
	if ownerTag != callerTag {
		compatError(w, http.StatusNotFound, "Media not found")
		return
	}
	state := s.compat()
	state.mu.Lock()
	stored, ok := state.media[id]
	state.mu.Unlock()
	if !ok {
		compatError(w, http.StatusNotFound, "Media not found")
		return
	}
	contentType := stored.MimeType
	if contentType == "" {
		contentType = compatMediaMimeTypes[strings.TrimPrefix(path.Ext(id), ".")]
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(stored.Content)))
	w.Header().Set("Content-Disposition", fmt.Sprintf("inline; filename=%q", id))
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(stored.Content)
}
