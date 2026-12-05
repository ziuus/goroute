package proxy

import (
	"net/http"
	"strings"

	"github.com/ziuus/goroute/pkg/config"
)

// requestKey resolves the calling virtual key from the request's credentials
// without enforcing anything (handlers enforce separately).
func (s *Server) requestKey(r *http.Request) *config.VirtualKey {
	if s.keyMgr == nil || !s.keyMgr.HasKeys() {
		return nil
	}
	token := rawBearer(r)
	if token == "" {
		return nil
	}
	ok, key, _ := s.keyMgr.Validate("Bearer "+token, "")
	if !ok {
		return nil
	}
	return key
}

// requestClient derives the agent client name from the user agent exactly like
// OmniRoute's agentContext.resolveClient.
func requestClient(r *http.Request) string {
	ua := strings.ToLower(strings.TrimSpace(r.Header.Get("User-Agent")))
	if ua == "" {
		return ""
	}
	switch {
	case strings.HasPrefix(ua, "claude-cli/") || strings.Contains(ua, "claude-code"):
		return "claude-code"
	case strings.HasPrefix(ua, "codex"):
		return "codex"
	case strings.HasPrefix(ua, "opencode"):
		return "opencode"
	}
	first := strings.FieldsFunc(ua, func(r rune) bool { return r == '/' || r == ' ' })
	if len(first) > 0 && len(first[0]) <= 40 {
		return first[0]
	}
	return ""
}

// requestClientSessionID reads the client session the way OmniRoute's
// resolveClientSessionId does: its own header first, then the shared session
// headers agent clients already send.
func requestClientSessionID(r *http.Request) string {
	if value := strings.TrimSpace(r.Header.Get("x-omniroute-session-id")); value != "" {
		return truncateRunes(value, 128)
	}
	for _, header := range []string{
		"x-opencode-session-id", "x-session-affinity", "x-session-id",
		"x-claude-code-session-id", "x-client-session-id",
	} {
		if value := strings.TrimSpace(r.Header.Get(header)); value != "" {
			return truncateRunes(value, 128)
		}
	}
	return ""
}

func truncateRunes(value string, max int) string {
	if len(value) <= max {
		return value
	}
	return value[:max]
}

// recordRequest attributes a completed request to its caller and client session
// before recording it, so the self-service views can report per-key usage.
func (s *Server) recordRequest(r *http.Request, entry RequestLog) {
	if r != nil {
		if key := s.requestKey(r); key != nil {
			entry.APIKeyID = key.ID
			entry.APIKeyName = key.Name
		}
		if entry.Client == "" {
			entry.Client = requestClient(r)
		}
		if entry.ClientSessionID == "" {
			entry.ClientSessionID = requestClientSessionID(r)
		}
		if entry.ProjectName == "" {
			entry.ProjectName = strings.TrimSpace(r.Header.Get("x-omniroute-project"))
			if entry.ProjectName != "" {
				entry.ProjectSource = "header"
			}
		}
		if entry.ProjectRepo == "" {
			entry.ProjectRepo = strings.TrimSpace(r.Header.Get("x-omniroute-project-repo"))
		}
	}
	RecordRequest(entry)
	s.recordQuotaConsumption(entry)
}
