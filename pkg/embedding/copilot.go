package embedding

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ziuus/goroute/pkg/upstream"
)

// GitHub Copilot embeddings authenticate with the short-lived `copilotToken`
// minted from the connection's GitHub OAuth token — never the OAuth token
// itself. The exchange mirrors OmniRoute's copilotToken module and the chat
// executor's GitHub identity headers.
//
// Minted tokens are valid for roughly half an hour, so they are cached per
// OAuth token and reused until shortly before `expires_at`. Concurrent requests
// for the same token share one exchange.
//
// GitHubCopilotTokenURL is a variable so tests can point the exchange at a stub.
var GitHubCopilotTokenURL = "https://api.github.com/copilot_internal/v2/token"

const (
	copilotCLIVersion   = "1.0.88"
	copilotTokenTimeout = 30 * time.Second
	// copilotTokenSkew renews a token slightly before GitHub expires it.
	copilotTokenSkew = 60 * time.Second
	// copilotTokenCacheLimit bounds the cache when many accounts are configured.
	copilotTokenCacheLimit = 64
)

var copilotMachineID = newCopilotMachineID()

func newCopilotMachineID() string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "goroute"
	}
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	encoded := hex.EncodeToString(raw[:])
	return encoded[0:8] + "-" + encoded[8:12] + "-" + encoded[12:16] + "-" + encoded[16:20] + "-" + encoded[20:]
}

// AuthError marks a credential the provider itself rejected (for example a
// revoked GitHub OAuth token), so the HTTP layer can answer 401 instead of
// reporting an upstream failure.
type AuthError struct{ Message string }

func (e *AuthError) Error() string { return e.Message }

// exchangeCopilotToken turns a GitHub OAuth token into a Copilot inference
// token, along with the moment it stops being usable.
func exchangeCopilotToken(ctx context.Context, oauthToken string) (string, time.Time, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, GitHubCopilotTokenURL, nil)
	if err != nil {
		return "", time.Time{}, err
	}
	req.Header.Set("Authorization", "Bearer "+oauthToken)
	req.Header.Set("User-Agent", "GithubCopilot/1.155.0")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-GitHub-Api-Version", "2024-04-01")

	client := &http.Client{Timeout: copilotTokenTimeout}
	resp, err := client.Do(req)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("exchange copilot token: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", time.Time{}, fmt.Errorf("read copilot token response: %w", err)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return "", time.Time{}, &AuthError{Message: fmt.Sprintf(
			"GitHub rejected the configured token during the Copilot token exchange (%d): %s",
			resp.StatusCode, strings.TrimSpace(string(body)))}
	}
	if resp.StatusCode != http.StatusOK {
		return "", time.Time{}, fmt.Errorf("copilot token exchange failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var parsed struct {
		Token     string `json:"token"`
		ExpiresAt int64  `json:"expires_at"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", time.Time{}, fmt.Errorf("decode copilot token response: %w", err)
	}
	if parsed.Token == "" {
		return "", time.Time{}, fmt.Errorf("empty token returned from copilot token exchange")
	}
	expires := time.Time{}
	if parsed.ExpiresAt > 0 {
		expires = time.Unix(parsed.ExpiresAt, 0).Add(-copilotTokenSkew)
	}
	return parsed.Token, expires, nil
}

// copilotTokenEntry is one slot in the cache: either an exchange in flight
// (done == false, waiters block on ready) or its settled result.
type copilotTokenEntry struct {
	done    bool
	ready   chan struct{}
	token   string
	expires time.Time
	err     error
}

// fresh reports whether the settled token is still usable at now. A token with
// no announced expiry is never reused, so an unknown lifetime can never pin a
// stale credential.
func (e *copilotTokenEntry) fresh(now time.Time) bool {
	return e.done && e.err == nil && !e.expires.IsZero() && now.Before(e.expires)
}

type copilotTokenCache struct {
	mu      sync.Mutex
	entries map[string]*copilotTokenEntry
}

var copilotTokens = &copilotTokenCache{entries: map[string]*copilotTokenEntry{}}

// prune drops settled, unusable slots once the cache is at its limit.
func (c *copilotTokenCache) prune(now time.Time) {
	if len(c.entries) < copilotTokenCacheLimit {
		return
	}
	for key, entry := range c.entries {
		if entry.done && !entry.fresh(now) {
			delete(c.entries, key)
		}
	}
}

// copilotToken returns a usable Copilot token for the OAuth token, minting one
// only when the cache holds nothing still valid.
func copilotToken(ctx context.Context, oauthToken string) (string, error) {
	c := copilotTokens
	for {
		c.mu.Lock()
		entry, ok := c.entries[oauthToken]
		if !ok || (entry.done && !entry.fresh(time.Now())) {
			c.prune(time.Now())
			entry = &copilotTokenEntry{ready: make(chan struct{})}
			c.entries[oauthToken] = entry
			c.mu.Unlock()
			return mintCopilotToken(ctx, oauthToken, entry)
		}
		if entry.done {
			token := entry.token
			c.mu.Unlock()
			return token, nil
		}
		ready := entry.ready
		c.mu.Unlock()

		select {
		case <-ready:
		case <-ctx.Done():
			return "", ctx.Err()
		}
		// A failed exchange is reported to everyone waiting on it instead of
		// being retried once per waiter.
		c.mu.Lock()
		waitErr := entry.err
		c.mu.Unlock()
		if waitErr != nil {
			return "", waitErr
		}
	}
}

func mintCopilotToken(ctx context.Context, oauthToken string, entry *copilotTokenEntry) (string, error) {
	token, expires, err := exchangeCopilotToken(ctx, oauthToken)
	c := copilotTokens
	c.mu.Lock()
	entry.token, entry.expires, entry.err, entry.done = token, expires, err, true
	close(entry.ready)
	c.mu.Unlock()
	if err != nil {
		return "", err
	}
	return token, nil
}

// resetCopilotTokens clears the cache; tests use it to isolate cases.
func resetCopilotTokens() {
	copilotTokens.mu.Lock()
	copilotTokens.entries = map[string]*copilotTokenEntry{}
	copilotTokens.mu.Unlock()
}

// copilotIdentityHeaders are the GitHub Copilot CLI inference headers OmniRoute
// sends; Copilot rejects or degrades requests from an unknown client shape.
func copilotIdentityHeaders() map[string]string {
	return map[string]string{
		"copilot-integration-id": "copilot-developer-cli",
		"editor-version":         "copilot/" + copilotCLIVersion,
		"user-agent":             "copilot/" + copilotCLIVersion + " (linux) term/unknown",
		"openai-intent":          "conversation-agent",
		"x-interaction-type":     "conversation-user",
		"copilot-harness-id":     "copilot-sdk",
		"x-github-api-version":   "2024-04-01",
		"x-client-machine-id":    copilotMachineID,
		"X-Initiator":            "user",
	}
}

func doGitHubCopilot(ctx context.Context, spec Spec, credential string, fields map[string]any) (*Result, error) {
	if strings.TrimSpace(credential) == "" {
		return nil, fmt.Errorf("provider %s requires a GitHub OAuth token to mint a Copilot token", spec.ProviderID)
	}
	token, err := copilotToken(ctx, credential)
	if err != nil {
		return nil, err
	}
	// Copilot answers 400 for a bare string `input`; the registry marks this
	// provider requiresArrayInput.
	if text, ok := fields["input"].(string); ok {
		fields["input"] = []string{text}
	}
	payload, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	headers := copilotIdentityHeaders()
	headers["Authorization"] = "Bearer " + token
	req, err := upstream.NewJSONRequest(ctx, spec.BaseURL, headers, payload)
	if err != nil {
		return nil, err
	}
	return upstream.Execute(req)
}
