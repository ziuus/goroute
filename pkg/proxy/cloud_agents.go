package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/ziuus/goroute/pkg/catalog"
	"github.com/ziuus/goroute/pkg/config"
)

// Cloud agent adapters ported from OmniRoute's src/lib/cloudAgent/agents/*.ts:
// same provider ids, create/status/message bodies, status inference and result
// extraction. Credentials come from GoRoute's compat credential store or a
// configured provider row; the stored baseUrl override is honoured so a
// self-hosted or stubbed endpoint can be used.

var cloudAgentProviders = []string{"jules", "devin", "codex-cloud", "cursor-cloud"}

var cloudAgentNames = map[string]string{
	"jules": "Jules", "devin": "Devin", "codex-cloud": "Codex Cloud", "cursor-cloud": "Cursor Cloud",
}

type cloudAgentCredential struct {
	ProviderID string    `json:"providerId"`
	APIKey     string    `json:"apiKey"`
	BaseURL    string    `json:"baseUrl"`
	UpdatedAt  time.Time `json:"updatedAt"`
}

type cloudAgentTask struct {
	ID          string
	ProviderID  string
	ExternalID  string
	Status      string
	Prompt      string
	Source      map[string]any
	Options     map[string]any
	Result      map[string]any
	Activities  []any
	Error       string
	CreatedAt   time.Time
	UpdatedAt   time.Time
	CompletedAt *time.Time
}

func (t *cloudAgentTask) wire() map[string]any {
	var completed any
	if t.CompletedAt != nil {
		completed = t.CompletedAt.UTC().Format(time.RFC3339Nano)
	}
	return map[string]any{
		"id": t.ID, "providerId": t.ProviderID, "externalId": nullableOr(t.ExternalID),
		"status": t.Status, "prompt": t.Prompt, "source": t.Source,
		"options": t.Options, "result": t.Result, "activities": t.Activities,
		"error":       nullableOr(t.Error),
		"createdAt":   t.CreatedAt.UTC().Format(time.RFC3339Nano),
		"updatedAt":   t.UpdatedAt.UTC().Format(time.RFC3339Nano),
		"completedAt": completed,
	}
}

func cloudAgentBaseURL(providerID, override string) string {
	if override != "" {
		return strings.TrimRight(override, "/")
	}
	switch providerID {
	case "devin":
		return "https://api.devin.ai/v1"
	case "jules":
		return "https://jules.googleapis.com/v1alpha"
	case "codex-cloud":
		return "https://api.openai.com/v1"
	case "cursor-cloud":
		return "https://api.cursor.com/v0"
	}
	return ""
}

func newCloudAgentTaskID() string {
	return fmt.Sprintf("task_%d_%s", time.Now().UnixMilli(), randomHex(8))
}

func newCloudAgentActivityID() string {
	return fmt.Sprintf("act_%d_%s", time.Now().UnixMilli(), randomHex(8))
}

// cloudAgentMapStatus is CloudAgentBase.mapStatus: lowercase substring match.
func cloudAgentMapStatus(status string) string {
	lower := strings.ToLower(status)
	switch {
	case strings.Contains(lower, "completed") || strings.Contains(lower, "done"):
		return "completed"
	case strings.Contains(lower, "failed") || strings.Contains(lower, "error"):
		return "failed"
	case strings.Contains(lower, "cancelled") || strings.Contains(lower, "canceled"):
		return "cancelled"
	case strings.Contains(lower, "running") || strings.Contains(lower, "active") ||
		strings.Contains(lower, "executing"):
		return "running"
	case strings.Contains(lower, "approval") || strings.Contains(lower, "plan"):
		return "awaiting_approval"
	case strings.Contains(lower, "pending") || strings.Contains(lower, "queued") ||
		strings.Contains(lower, "waiting"):
		return "queued"
	}
	return "queued"
}

var cursorStatusMap = map[string]string{
	"CREATING": "queued", "PENDING": "queued", "QUEUED": "queued",
	"RUNNING": "running", "FINISHED": "completed", "COMPLETED": "completed",
	"ERROR": "failed", "FAILED": "failed", "CANCELLED": "cancelled", "EXPIRED": "failed",
}

func cloudAgentMapCursorStatus(status string) string {
	if status == "" {
		return "queued"
	}
	if mapped, ok := cursorStatusMap[strings.ToUpper(status)]; ok {
		return mapped
	}
	return cloudAgentMapStatus(status)
}

func (s *Server) cloudAgentCredential(providerID string) (cloudAgentCredential, bool) {
	state := s.compat()
	state.mu.Lock()
	cred, ok := state.agentCreds[providerID]
	state.mu.Unlock()
	if ok && cred.APIKey != "" {
		return cred, true
	}
	cfg, _ := config.Load(s.cfgPath)
	if cfg != nil {
		for i := range cfg.Providers {
			p := &cfg.Providers[i]
			entry := catalog.FindEntry(providerID)
			if p.ID != providerID && (entry == nil || p.ID != entry.Alias) {
				continue
			}
			apiKey := providerCredential(p)
			if apiKey == "" {
				continue
			}
			return cloudAgentCredential{
				ProviderID: providerID, APIKey: apiKey, BaseURL: p.BaseURL, UpdatedAt: time.Now().UTC(),
			}, true
		}
	}
	return cloudAgentCredential{}, false
}

func cloudAgentMask(key string) string {
	if len(key) <= 4 {
		return "****"
	}
	return "****" + key[len(key)-4:]
}

func (s *Server) handleAgentCredentials(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.compatAuthorize(r); !ok {
		compatError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	state := s.compat()
	if r.Method == http.MethodPost {
		var body struct {
			ProviderID string `json:"providerId"`
			APIKey     string `json:"apiKey"`
			BaseURL    string `json:"baseUrl"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
			cloudAgentValidation(w, "providerId and apiKey are required")
			return
		}
		known := false
		for _, id := range cloudAgentProviders {
			if id == body.ProviderID {
				known = true
			}
		}
		if !known || body.APIKey == "" {
			cloudAgentValidation(w, "providerId and apiKey are required")
			return
		}
		if body.BaseURL != "" {
			parsed, err := url.Parse(body.BaseURL)
			if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
				cloudAgentValidation(w, "baseUrl must be a valid URL")
				return
			}
		}
		cred := cloudAgentCredential{
			ProviderID: body.ProviderID, APIKey: body.APIKey,
			BaseURL: body.BaseURL, UpdatedAt: time.Now().UTC(),
		}
		state.mu.Lock()
		state.agentCreds[body.ProviderID] = cred
		state.mu.Unlock()
		compatJSON(w, http.StatusCreated, map[string]any{"data": map[string]any{
			"providerId": cred.ProviderID, "apiKey": cloudAgentMask(cred.APIKey),
			"baseUrl": nullableOr(cred.BaseURL),
		}})
		return
	}
	data := []map[string]any{}
	state.mu.Lock()
	for _, cred := range state.agentCreds {
		data = append(data, map[string]any{
			"providerId": cred.ProviderID, "apiKey": cloudAgentMask(cred.APIKey),
			"baseUrl":   nullableOr(cred.BaseURL),
			"updatedAt": cred.UpdatedAt.UTC().Format(time.RFC3339Nano),
		})
	}
	state.mu.Unlock()
	sort.Slice(data, func(i, j int) bool {
		return data[i]["providerId"].(string) < data[j]["providerId"].(string)
	})
	compatJSON(w, http.StatusOK, map[string]any{"data": data})
}

func cloudAgentValidation(w http.ResponseWriter, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": "Validation failed", "details": []map[string]any{{"message": message}},
	})
}

func cloudAgentFailure(w http.ResponseWriter, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusInternalServerError)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": message})
}

func (s *Server) handleAgentHealth(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.compatAuthorize(r); !ok {
		compatError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	type health struct {
		ID        string `json:"id"`
		Name      string `json:"name"`
		Connected bool   `json:"connected"`
		LatencyMs int64  `json:"latencyMs"`
		Error     string `json:"error,omitempty"`
	}
	results := make([]health, 0, len(cloudAgentProviders))
	for _, id := range cloudAgentProviders {
		row := health{ID: id, Name: cloudAgentNames[id]}
		cred, ok := s.cloudAgentCredential(id)
		if !ok {
			row.Error = "No credentials configured"
			results = append(results, row)
			continue
		}
		start := time.Now()
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		probe := cloudAgentBaseURL(id, cred.BaseURL)
		path := "/sessions"
		switch id {
		case "codex-cloud":
			path = "/codex/cloud/tasks"
		case "cursor-cloud":
			path = "/agents"
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, probe+path, nil)
		cloudAgentAuthorize(req, id, cred.APIKey)
		resp, err := http.DefaultClient.Do(req)
		cancel()
		row.LatencyMs = time.Since(start).Milliseconds()
		if err != nil {
			row.Error = err.Error()
		} else {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			row.Connected = resp.StatusCode < 400
			if !row.Connected {
				row.Error = fmt.Sprintf("Provider returned HTTP %d", resp.StatusCode)
			}
		}
		results = append(results, row)
	}
	compatJSON(w, http.StatusOK, map[string]any{"providers": results})
}

func cloudAgentAuthorize(req *http.Request, providerID, apiKey string) {
	if providerID == "jules" {
		req.Header.Set("X-Goog-Api-Key", apiKey)
		return
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
}

// cloudAgentCall performs one adapter request and decodes a JSON object.
// Non-2xx answers carry the upstream status but adapters report a fixed 500
// message to the route caller, exactly like OmniRoute's try/catch.
func cloudAgentCall(ctx context.Context, providerID string, cred cloudAgentCredential, method, path string, body any) (map[string]any, int, error) {
	base := cloudAgentBaseURL(providerID, cred.BaseURL)
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, reader)
	if err != nil {
		return nil, 0, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	cloudAgentAuthorize(req, providerID, cred.APIKey)
	resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, resp.StatusCode, fmt.Errorf("upstream returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var decoded map[string]any
	if len(bytes.TrimSpace(raw)) > 0 {
		_ = json.Unmarshal(raw, &decoded)
	}
	if decoded == nil {
		decoded = map[string]any{}
	}
	return decoded, resp.StatusCode, nil
}

func cloudAgentString(value any) string {
	text, _ := value.(string)
	return text
}

func cloudAgentPullRequest(outputs any) map[string]any {
	list, _ := outputs.([]any)
	for _, item := range list {
		output, _ := item.(map[string]any)
		pull, _ := output["pullRequest"].(map[string]any)
		if pull == nil || cloudAgentString(pull["url"]) == "" {
			continue
		}
		result := map[string]any{"prUrl": cloudAgentString(pull["url"])}
		if description := cloudAgentString(pull["description"]); description != "" {
			result["commitMessage"] = description
		}
		if title := cloudAgentString(pull["title"]); title != "" {
			result["summary"] = title
		}
		return result
	}
	return nil
}

func cloudAgentJulesActivities(raw []any) []any {
	activities := make([]any, 0, len(raw))
	for _, item := range raw {
		act, _ := item.(map[string]any)
		if act == nil {
			continue
		}
		kind := "command"
		content := ""
		if plan, ok := act["planGenerated"].(map[string]any); ok {
			kind = "plan"
			planBody, _ := plan["plan"].(map[string]any)
			steps, _ := planBody["steps"].([]any)
			titles := []string{}
			for _, step := range steps {
				row, _ := step.(map[string]any)
				if title, ok := row["title"].(string); ok && title != "" {
					titles = append(titles, title)
				}
			}
			content = strings.Join(titles, "\n")
		} else if _, ok := act["sessionCompleted"]; ok {
			kind = "completion"
			content = "Session completed"
		} else if _, ok := act["planApproved"]; ok {
			kind = "message"
			content = "Plan approved"
		} else if progress, ok := act["progressUpdated"].(map[string]any); ok {
			parts := []string{}
			for _, field := range []string{"title", "description"} {
				if text := cloudAgentString(progress[field]); text != "" {
					parts = append(parts, text)
				}
			}
			content = strings.Join(parts, ": ")
		}
		id := cloudAgentString(act["id"])
		if id == "" {
			id = newCloudAgentActivityID()
		}
		timestamp := cloudAgentString(act["createTime"])
		if timestamp == "" {
			timestamp = time.Now().UTC().Format(time.RFC3339Nano)
		}
		activities = append(activities, map[string]any{
			"id": id, "type": kind, "content": content, "timestamp": timestamp,
		})
	}
	return activities
}

func cloudAgentJulesError(data map[string]any) string {
	if text := cloudAgentString(data["error"]); strings.TrimSpace(text) != "" {
		return strings.TrimSpace(text)
	}
	if obj, ok := data["error"].(map[string]any); ok {
		if text := cloudAgentString(obj["message"]); strings.TrimSpace(text) != "" {
			return strings.TrimSpace(text)
		}
	}
	return ""
}

func cloudAgentJulesStatus(data map[string]any, activities []any) string {
	if cloudAgentPullRequest(data["outputs"]) != nil {
		return "completed"
	}
	completed, generated, approved := false, false, false
	for _, item := range activities {
		act, _ := item.(map[string]any)
		if act == nil {
			continue
		}
		if _, ok := act["sessionCompleted"]; ok {
			completed = true
		}
		if _, ok := act["planGenerated"]; ok {
			generated = true
		}
		if _, ok := act["planApproved"]; ok {
			approved = true
		}
	}
	if completed {
		return "completed"
	}
	if generated && !approved {
		return "awaiting_approval"
	}
	if cloudAgentJulesError(data) != "" {
		return "failed"
	}
	state := strings.ToLower(cloudAgentString(data["state"]))
	switch {
	case strings.Contains(state, "failed") || strings.Contains(state, "error"):
		return "failed"
	case strings.Contains(state, "cancelled") || strings.Contains(state, "canceled"):
		return "cancelled"
	case strings.Contains(state, "completed") || strings.Contains(state, "done"):
		return "completed"
	case strings.Contains(state, "pending") || strings.Contains(state, "queued"):
		return "queued"
	case strings.Contains(state, "running") || strings.Contains(state, "active"):
		return "running"
	}
	for _, item := range activities {
		if act, _ := item.(map[string]any); act != nil {
			if _, ok := act["progressUpdated"]; ok {
				return "running"
			}
		}
	}
	return "queued"
}

func cloudAgentRepoParts(source map[string]any) (repoURL, repoName, branch string) {
	repoURL = cloudAgentString(source["repoUrl"])
	repoName = cloudAgentString(source["repoName"])
	branch = cloudAgentString(source["branch"])
	return
}

func cloudAgentPullOwnerRepo(repoURL, repoName string) (string, string) {
	normalized := repoURL
	if !strings.Contains(normalized, "://") {
		normalized = "https://" + normalized
	}
	if parsed, err := url.Parse(normalized); err == nil {
		parts := []string{}
		for _, part := range strings.Split(parsed.Path, "/") {
			if part != "" {
				parts = append(parts, part)
			}
		}
		if len(parts) >= 2 {
			return parts[0], strings.TrimSuffix(parts[1], ".git")
		}
	}
	parts := []string{}
	for _, part := range strings.Split(repoURL, "/") {
		if part != "" {
			parts = append(parts, part)
		}
	}
	owner, repo := "", strings.TrimSpace(repoName)
	if len(parts) >= 2 {
		owner = parts[len(parts)-2]
		repo = strings.TrimSuffix(parts[len(parts)-1], ".git")
	}
	if repo == "" {
		repo = strings.TrimSpace(repoName)
	}
	return owner, repo
}

func cloudAgentJulesSessionID(externalID string) string {
	trimmed := strings.TrimSpace(externalID)
	if strings.HasPrefix(trimmed, "sessions/") {
		return strings.TrimPrefix(trimmed, "sessions/")
	}
	return trimmed
}

func cloudAgentJulesSourceBranch(source map[string]any) string {
	githubRepo, _ := source["githubRepo"].(map[string]any)
	context, _ := source["githubRepoContext"].(map[string]any)
	candidates := []any{}
	if context != nil {
		candidates = append(candidates, context["startingBranch"], context["defaultBranch"])
	}
	if githubRepo != nil {
		candidates = append(candidates, githubRepo["defaultBranch"])
	}
	candidates = append(candidates, source["defaultBranch"])
	for _, candidate := range candidates {
		if text, ok := candidate.(string); ok && strings.TrimSpace(text) != "" {
			return strings.TrimSpace(text)
		}
	}
	return ""
}

func (s *Server) cloudAgentCreate(ctx context.Context, providerID string, cred cloudAgentCredential, prompt string, source, options map[string]any) (*cloudAgentTask, error) {
	repoURL, repoName, branch := cloudAgentRepoParts(source)
	task := &cloudAgentTask{
		ID: newCloudAgentTaskID(), ProviderID: providerID, Status: "queued",
		Prompt: prompt, Source: source, Options: options,
		Activities: []any{}, CreatedAt: time.Now().UTC(),
	}
	task.UpdatedAt = task.CreatedAt
	var body map[string]any
	var path string
	switch providerID {
	case "devin":
		body = map[string]any{"prompt": prompt, "repo_url": repoURL}
		if branch != "" {
			body["branch"] = branch
		}
		path = "/sessions"
	case "jules":
		owner, repo := cloudAgentPullOwnerRepo(repoURL, repoName)
		title := repoName
		if title == "" {
			title = repo
		}
		starting := branch
		if starting == "" {
			starting = "main"
		}
		body = map[string]any{
			"prompt": prompt, "title": title,
			"sourceContext": map[string]any{
				"source":            "sources/github/" + owner + "/" + repo,
				"githubRepoContext": map[string]any{"startingBranch": starting},
			},
		}
		if auto, _ := options["autoCreatePr"].(bool); auto {
			body["automationMode"] = "AUTO_CREATE_PR"
		}
		if required, _ := options["planApprovalRequired"].(bool); required {
			body["requirePlanApproval"] = true
		}
		path = "/sessions"
	case "codex-cloud":
		body = map[string]any{"prompt": prompt, "repository_context": repoURL}
		if branch != "" {
			body["branch"] = branch
		}
		if environment, ok := options["environment"].(map[string]any); ok && environment != nil {
			body["environment"] = map[string]any{"setup": environment}
		}
		path = "/codex/cloud/tasks"
	case "cursor-cloud":
		cursorSource := map[string]any{"repository": repoURL}
		if branch != "" {
			cursorSource["ref"] = branch
		}
		body = map[string]any{"prompt": map[string]any{"text": prompt}, "source": cursorSource}
		if auto, _ := options["autoCreatePr"].(bool); auto {
			body["autoCreatePr"] = true
		}
		path = "/agents"
	default:
		return nil, fmt.Errorf("unknown provider: %s", providerID)
	}
	data, _, err := cloudAgentCall(ctx, providerID, cred, http.MethodPost, path, body)
	if err != nil {
		return nil, err
	}
	switch providerID {
	case "jules":
		task.ExternalID = cloudAgentString(data["id"])
		if task.ExternalID == "" {
			task.ExternalID = cloudAgentJulesSessionID(cloudAgentString(data["name"]))
		}
		if task.ExternalID == "" {
			task.ExternalID = task.ID
		}
		task.Status = "queued"
	case "devin":
		task.ExternalID = cloudAgentString(data["id"])
		task.Status = cloudAgentMapStatus(cloudAgentString(data["status"]) + "created")
		if status := cloudAgentString(data["status"]); status != "" {
			task.Status = cloudAgentMapStatus(status)
		}
	case "codex-cloud":
		task.ExternalID = cloudAgentString(data["id"])
		status := cloudAgentString(data["status"])
		if status == "" {
			status = "pending"
		}
		task.Status = cloudAgentMapStatus(status)
	case "cursor-cloud":
		task.ExternalID = cloudAgentString(data["id"])
		task.Status = cloudAgentMapCursorStatus(cloudAgentString(data["status"]))
	}
	return task, nil
}

func (s *Server) cloudAgentSync(ctx context.Context, task *cloudAgentTask, cred cloudAgentCredential) {
	if task.ExternalID == "" || task.ProviderID == "" {
		return
	}
	id := task.ExternalID
	path := ""
	switch task.ProviderID {
	case "devin":
		path = "/sessions/" + id
	case "jules":
		path = "/sessions/" + cloudAgentJulesSessionID(id)
	case "codex-cloud":
		path = "/codex/cloud/tasks/" + id
	case "cursor-cloud":
		path = "/agents/" + url.PathEscape(id)
	}
	data, _, err := cloudAgentCall(ctx, task.ProviderID, cred, http.MethodGet, path, nil)
	if err != nil {
		return
	}
	task.Activities = []any{}
	task.Result = nil
	task.Error = ""
	switch task.ProviderID {
	case "devin":
		task.Status = cloudAgentMapStatus(cloudAgentString(data["status"]) + "created")
		if status := cloudAgentString(data["status"]); status != "" {
			task.Status = cloudAgentMapStatus(status)
		}
		if messages, ok := data["messages"].([]any); ok {
			for _, item := range messages {
				message, _ := item.(map[string]any)
				if message == nil {
					continue
				}
				timestamp := cloudAgentString(message["created_at"])
				if timestamp == "" {
					timestamp = time.Now().UTC().Format(time.RFC3339Nano)
				}
				task.Activities = append(task.Activities, map[string]any{
					"id": newCloudAgentActivityID(), "type": "message",
					"content": cloudAgentString(message["content"]), "timestamp": timestamp,
				})
			}
		}
		if task.Status == "completed" && cloudAgentString(data["output"]) != "" {
			task.Result = map[string]any{
				"prUrl": data["pr_url"], "summary": data["output"], "duration": data["duration"],
			}
		}
		task.Error = cloudAgentString(data["error"])
	case "jules":
		sessionID := cloudAgentJulesSessionID(id)
		activities, _, activityErr := cloudAgentCall(ctx, "jules", cred, http.MethodGet,
			"/sessions/"+sessionID+"/activities?pageSize=30", nil)
		raw := []any{}
		if activityErr == nil {
			if list, ok := activities["activities"].([]any); ok {
				raw = list
			}
		}
		task.Activities = cloudAgentJulesActivities(raw)
		task.Status = cloudAgentJulesStatus(data, raw)
		task.Result = cloudAgentPullRequest(data["outputs"])
		task.Error = cloudAgentJulesError(data)
	case "codex-cloud":
		status := cloudAgentString(data["status"])
		if status == "" {
			status = "pending"
		}
		task.Status = cloudAgentMapStatus(status)
		if subagents, ok := data["subagents"].([]any); ok {
			for _, item := range subagents {
				sub, _ := item.(map[string]any)
				if sub == nil {
					continue
				}
				task.Activities = append(task.Activities, map[string]any{
					"id": newCloudAgentActivityID(), "type": "command",
					"content":   fmt.Sprintf("Subagent: %v - %v", sub["name"], sub["status"]),
					"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
				})
			}
		}
		result, _ := data["result"].(map[string]any)
		prURL := cloudAgentString(data["pr_url"])
		if prURL == "" && result != nil {
			prURL = cloudAgentString(result["pr_url"])
		}
		if task.Status == "completed" && (result != nil || prURL != "") {
			entry := map[string]any{"prUrl": prURL}
			if result != nil {
				entry["commitMessage"] = result["commit_message"]
				entry["summary"] = result["summary"]
			}
			entry["duration"] = data["elapsed_time"]
			task.Result = entry
		}
		task.Error = cloudAgentString(data["error"])
		if task.Error == "" {
			task.Error = cloudAgentString(data["error_message"])
		}
	case "cursor-cloud":
		task.Status = cloudAgentMapCursorStatus(cloudAgentString(data["status"]))
		if conversation, ok := data["conversation"].([]any); ok {
			for _, item := range conversation {
				message, _ := item.(map[string]any)
				if message == nil {
					continue
				}
				timestamp := cloudAgentString(message["createdAt"])
				if timestamp == "" {
					timestamp = time.Now().UTC().Format(time.RFC3339Nano)
				}
				task.Activities = append(task.Activities, map[string]any{
					"id": newCloudAgentActivityID(), "type": "message",
					"content": cloudAgentString(message["text"]), "timestamp": timestamp,
				})
			}
		}
		if task.Status == "completed" {
			target, _ := data["target"].(map[string]any)
			result := map[string]any{}
			if target != nil {
				if prURL := cloudAgentString(target["prUrl"]); prURL != "" {
					result["prUrl"] = prURL
				} else if targetURL := cloudAgentString(target["url"]); targetURL != "" {
					result["prUrl"] = targetURL
				}
			}
			if summary := cloudAgentString(data["summary"]); summary != "" {
				result["summary"] = summary
			}
			if len(result) > 0 {
				task.Result = result
			}
		}
		task.Error = cloudAgentString(data["error"])
	}
	task.UpdatedAt = time.Now().UTC()
	if task.Status == "completed" || task.Status == "failed" {
		completed := task.UpdatedAt
		task.CompletedAt = &completed
	}
}

func (s *Server) handleAgentTasks(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.compatAuthorize(r); !ok {
		compatError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	state := s.compat()
	if r.Method == http.MethodPost {
		var body struct {
			ProviderID string         `json:"providerId"`
			Prompt     string         `json:"prompt"`
			Source     map[string]any `json:"source"`
			Options    map[string]any `json:"options"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
			cloudAgentValidation(w, "providerId, prompt and source are required")
			return
		}
		known := false
		for _, id := range cloudAgentProviders {
			if id == body.ProviderID {
				known = true
			}
		}
		if !known {
			compatError(w, http.StatusBadRequest, "Unknown provider: "+body.ProviderID)
			return
		}
		prompt := strings.TrimSpace(body.Prompt)
		repoName := cloudAgentString(body.Source["repoName"])
		repoURL := cloudAgentString(body.Source["repoUrl"])
		parsed, _ := url.Parse(repoURL)
		if prompt == "" || len(prompt) > 10000 || repoName == "" || repoURL == "" ||
			parsed == nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			cloudAgentValidation(w, "providerId, prompt and source are required")
			return
		}
		cred, ok := s.cloudAgentCredential(body.ProviderID)
		if !ok {
			compatError(w, http.StatusBadRequest, "No active credentials configured for cloud agent provider: "+body.ProviderID)
			return
		}
		options := body.Options
		if options == nil {
			options = map[string]any{}
		}
		task, err := s.cloudAgentCreate(r.Context(), body.ProviderID, cred, prompt, body.Source, options)
		if err != nil {
			cloudAgentFailure(w, err.Error())
			return
		}
		state.mu.Lock()
		state.tasks[task.ID] = task
		state.mu.Unlock()
		source := task.Source
		compatJSON(w, http.StatusCreated, map[string]any{"data": map[string]any{
			"id": task.ID, "providerId": task.ProviderID,
			"externalId": nullableOr(task.ExternalID), "status": task.Status,
			"prompt": task.Prompt, "source": source, "options": task.Options,
			"createdAt": task.CreatedAt.UTC().Format(time.RFC3339Nano),
		}})
		return
	}

	if r.Method == http.MethodDelete {
		id := strings.TrimSpace(r.URL.Query().Get("id"))
		if id == "" {
			compatError(w, http.StatusBadRequest, "Task ID required")
			return
		}
		state.mu.Lock()
		delete(state.tasks, id)
		state.mu.Unlock()
		compatJSON(w, http.StatusOK, map[string]any{"success": true})
		return
	}

	limit := 50
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			if n < 1 {
				n = 1
			}
			if n > 500 {
				n = 500
			}
			limit = n
		}
	}
	providerFilter := r.URL.Query().Get("provider")
	statusFilter := r.URL.Query().Get("status")
	state.mu.Lock()
	tasks := make([]*cloudAgentTask, 0, len(state.tasks))
	for _, task := range state.tasks {
		if providerFilter != "" && task.ProviderID != providerFilter {
			continue
		}
		if statusFilter != "" && task.Status != statusFilter {
			continue
		}
		tasks = append(tasks, task)
	}
	state.mu.Unlock()
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].CreatedAt.After(tasks[j].CreatedAt) })
	if len(tasks) > limit {
		tasks = tasks[:limit]
	}
	data := make([]map[string]any, 0, len(tasks))
	for _, task := range tasks {
		data = append(data, task.wire())
	}
	compatJSON(w, http.StatusOK, map[string]any{"data": data})
}

func (s *Server) handleAgentTaskByID(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.compatAuthorize(r); !ok {
		compatError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	id := chi.URLParam(r, "id")
	state := s.compat()
	state.mu.Lock()
	task := state.tasks[id]
	state.mu.Unlock()
	if task == nil {
		compatPlainError(w, http.StatusNotFound, "Task not found")
		return
	}
	if r.Method == http.MethodDelete {
		state.mu.Lock()
		delete(state.tasks, id)
		state.mu.Unlock()
		compatJSON(w, http.StatusOK, map[string]any{"success": true})
		return
	}
	cred, hasCred := s.cloudAgentCredential(task.ProviderID)
	if r.Method == http.MethodGet {
		if hasCred {
			s.cloudAgentSync(r.Context(), task, cred)
		}
		compatJSON(w, http.StatusOK, map[string]any{"data": task.wire()})
		return
	}

	var body struct {
		Action  string `json:"action"`
		Message string `json:"message"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		cloudAgentValidation(w, "action is required")
		return
	}
	switch body.Action {
	case "approve":
		if task.ExternalID == "" {
			compatError(w, http.StatusBadRequest, "No external task to approve")
			return
		}
		if !hasCred {
			compatError(w, http.StatusBadRequest, "No active credentials configured for cloud agent provider: "+task.ProviderID)
			return
		}
		if task.ProviderID != "jules" {
			cloudAgentFailure(w, cloudAgentApprovalUnsupported(task.ProviderID))
			return
		}
		_, _, err := cloudAgentCall(r.Context(), "jules", cred, http.MethodPost,
			"/sessions/"+cloudAgentJulesSessionID(task.ExternalID)+":approvePlan", map[string]any{})
		if err != nil {
			cloudAgentFailure(w, err.Error())
			return
		}
		task.Status = "running"
	case "message":
		message := strings.TrimSpace(body.Message)
		if message == "" {
			cloudAgentValidation(w, "message is required")
			return
		}
		if task.ExternalID == "" {
			compatError(w, http.StatusBadRequest, "No external task to message")
			return
		}
		if !hasCred {
			compatError(w, http.StatusBadRequest, "No active credentials configured for cloud agent provider: "+task.ProviderID)
			return
		}
		var path string
		var payload map[string]any
		switch task.ProviderID {
		case "devin":
			path = "/sessions/" + task.ExternalID + "/message"
			payload = map[string]any{"content": message}
		case "jules":
			path = "/sessions/" + cloudAgentJulesSessionID(task.ExternalID) + ":sendMessage"
			payload = map[string]any{"prompt": message}
		case "codex-cloud":
			path = "/codex/cloud/tasks/" + task.ExternalID + "/followup"
			payload = map[string]any{"message": message}
		case "cursor-cloud":
			path = "/agents/" + url.PathEscape(task.ExternalID) + "/followup"
			payload = map[string]any{"prompt": map[string]any{"text": message}}
		}
		if _, _, err := cloudAgentCall(r.Context(), task.ProviderID, cred, http.MethodPost, path, payload); err != nil {
			cloudAgentFailure(w, err.Error())
			return
		}
		activity := map[string]any{
			"id": newCloudAgentActivityID(), "type": "message", "content": message,
			"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		}
		task.Activities = append(task.Activities, activity)
	case "cancel":
		task.Status = "cancelled"
		now := time.Now().UTC()
		task.CompletedAt = &now
	default:
		cloudAgentValidation(w, "action must be approve, message or cancel")
		return
	}
	task.UpdatedAt = time.Now().UTC()
	compatJSON(w, http.StatusOK, map[string]any{"success": true, "data": task.wire()})
}

func cloudAgentApprovalUnsupported(providerID string) string {
	switch providerID {
	case "devin":
		return "Devin does not support plan approval - it auto-plans"
	case "codex-cloud":
		return "Codex Cloud does not support plan approval - it auto-plans"
	case "cursor-cloud":
		return "Cursor Cloud Agents run autonomously and do not support plan approval"
	}
	return "Plan approval is not supported"
}
