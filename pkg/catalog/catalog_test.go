package catalog

import (
	"strings"
	"testing"
)

func TestAllEntriesAreUniqueAndWellFormed(t *testing.T) {
	all := All()
	if len(all) < 300 {
		t.Fatalf("expected the full upstream provider catalog, got %d entries", len(all))
	}

	seen := make(map[string]bool, len(all))
	for _, e := range all {
		if e.ID == "" {
			t.Fatal("found catalog entry with empty ID")
		}
		if seen[e.ID] {
			t.Fatalf("duplicate catalog entry ID %q", e.ID)
		}
		seen[e.ID] = true
		if e.Name == "" {
			t.Errorf("provider %q has no name", e.ID)
		}
		if !e.Compatible {
			if e.Credential == "" {
				t.Errorf("unsupported provider %q does not name the credential it needs", e.ID)
			}
			continue
		}
		hasHTTP := strings.HasPrefix(e.BaseURL, "http://") || strings.HasPrefix(e.BaseURL, "https://")
		native := e.Type == "antigravity" || e.Type == "kiro" || e.Type == "codex" ||
			e.Type == "copilot" || e.Type == "cursor" || e.Type == "bedrock" || e.Type == "auto" ||
			e.Type == "ws" || e.Type == "stdio" || e.Type == "fetch" ||
			e.Type == "task" || e.Type == "zed" || e.Type == "poe" || e.Type == "systemone"
		// A row can be compatible through a media family even when its chat
		// entry has no usable HTTP endpoint (vertex) or its OCR resource
		// endpoint is supplied by the caller (Azure DI, Vertex DeepSeek OCR).
		familyExecutable := e.MusicSupported() || e.OCRSupported() || e.UpscaleSupported()
		// needs_base rows have no fixed endpoint in upstream either: the
		// caller supplies the resource/deployment URL at configuration time.
		if !hasHTTP && !native && !familyExecutable && !e.NeedsBaseURL {
			t.Errorf("compatible provider %q has non-HTTP base URL %q", e.ID, e.BaseURL)
		}
		if e.Type == "unsupported" && !familyExecutable {
			t.Errorf("provider %q is marked compatible but has unsupported type", e.ID)
		}
	}
}

func TestFindEntryPrefersAuthoritativeEndpoint(t *testing.T) {
	// The generated registry must win over the curated fallback, otherwise
	// providers resolve to marketing homepages instead of API endpoints.
	groq := FindEntry("groq")
	if groq == nil {
		t.Fatal("groq missing from catalog")
	}
	if groq.BaseURL != "https://api.groq.com/openai/v1" {
		t.Errorf("expected groq API endpoint, got %q", groq.BaseURL)
	}
	if len(groq.Models) == 0 {
		t.Error("groq should expose its model list")
	}
	if !groq.Compatible {
		t.Error("groq should be usable by the generic OpenAI executor")
	}

	if e := FindEntry("not-a-real-provider"); e != nil {
		t.Errorf("unexpected catalog match: %+v", e)
	}
}

func TestMediaFamiliesAreCatalogued(t *testing.T) {
	var images, videos int
	for _, e := range All() {
		if e.Type == "image" {
			images++
			if e.Compatible {
				// A compatible image row may be reached through music/OCR/upscale
				// instead of its image protocol (e.g. topaz upscales only).
				if (e.ImageBaseURL == "" || !ImageFormatSupported(e.ImageFormat)) &&
					!e.MusicSupported() && !e.OCRSupported() && !e.UpscaleSupported() {
					t.Errorf("compatible image provider %q lacks an executable endpoint/format", e.ID)
				}
			} else if !strings.Contains(e.CredentialRequirement(), "not implemented") {
				t.Errorf("unsupported image provider %q lacks a precise reason: %q", e.ID, e.CredentialRequirement())
			}
		}
		if e.Type == "video" {
			videos++
			if e.Compatible {
				if (e.VideoBaseURL == "" || !VideoFormatSupported(e.VideoFormat)) &&
					!e.MusicSupported() && !e.OCRSupported() && !e.UpscaleSupported() {
					t.Errorf("compatible video provider %q lacks an executable endpoint/format", e.ID)
				}
			} else if !strings.Contains(e.CredentialRequirement(), "not implemented") {
				t.Errorf("unsupported video provider %q lacks a precise reason: %q", e.ID, e.CredentialRequirement())
			}
		}
	}
	if images == 0 || videos == 0 {
		t.Fatalf("media families missing from catalog (images=%d videos=%d)", images, videos)
	}
	for _, id := range []string{"black-forest-labs", "stability-ai", "runwayml"} {
		entry := FindEntry(id)
		if entry == nil || !entry.Compatible {
			t.Errorf("expected %s to be executable", id)
		}
	}
}

func TestNewExecutableFamiliesAreCatalogued(t *testing.T) {
	want := map[string]bool{"search": false, "web-cookie": false,
		"audio": false, "openai-responses": false}
	for _, e := range All() {
		if _, ok := want[e.Type]; ok && e.Compatible {
			want[e.Type] = true
			if !strings.HasPrefix(e.BaseURL, "http") {
				t.Errorf("%s provider %q has no endpoint", e.Type, e.ID)
			}
		}
	}
	for family, present := range want {
		if !present {
			t.Errorf("no executable %s provider in the catalog", family)
		}
	}
}

func TestSpecialtyFamiliesAreCatalogued(t *testing.T) {
	var embeddings, reranks, moderations int
	for _, e := range All() {
		switch e.Type {
		case "embedding", "rerank", "moderation":
			// A specialty-only row is executable exactly when its declared
			// protocol is implemented; compatibility is never assumed.
			var supported bool
			switch e.Type {
			case "embedding":
				embeddings++
				supported = e.EmbeddingSupported()
			case "rerank":
				reranks++
				supported = e.RerankSupported()
			case "moderation":
				moderations++
				supported = e.ModerationSupported()
			}
			if e.Compatible != supported {
				t.Errorf("%s provider %q compatible=%v but runtime support=%v", e.Type, e.ID, e.Compatible, supported)
			}
			if !e.Compatible && !strings.Contains(e.CredentialRequirement(), "not implemented") {
				t.Errorf("unsupported %s provider %q lacks a precise reason: %q", e.Type, e.ID, e.CredentialRequirement())
			}
		}
	}
	if embeddings == 0 || reranks == 0 {
		t.Fatalf("specialty-only rows missing (embedding=%d rerank=%d moderation=%d)", embeddings, reranks, moderations)
	}

	// Chat providers may expose specialty endpoints; the family support is
	// reported independently of chat compatibility.
	openai := FindEntry("openai")
	if openai == nil || !openai.EmbeddingSupported() || !openai.ModerationSupported() {
		t.Fatalf("openai should execute embeddings and moderation: %+v", openai)
	}
	if e := FindEntry("cohere"); e == nil || !e.EmbeddingSupported() || !e.RerankSupported() {
		t.Errorf("cohere should execute embeddings and rerank")
	}
	if e := FindEntry("cohere"); e != nil && e.EmbeddingFormat != "cohere" {
		t.Errorf("cohere embed protocol = %q, want cohere", e.EmbeddingFormat)
	}

	// Both auth-specific embedding protocols are executable: Bedrock signs
	// InvokeModel with SigV4 (or a Bedrock API key) and GitHub mints a Copilot
	// token from the connection's OAuth token. No family reason may remain.
	for _, id := range []string{"bedrock", "github"} {
		e := FindEntry(id)
		if e == nil || e.EmbeddingBaseURL == "" {
			t.Fatalf("%s embedding entry missing", id)
		}
		if !e.EmbeddingSupported() {
			t.Errorf("%s embedding must be executable, format %q", id, e.EmbeddingFormat)
		}
		if e.EmbeddingUnsupportedReason != "" {
			t.Errorf("%s embedding still reports a reason: %q", id, e.EmbeddingUnsupportedReason)
		}
	}
	if format := FindEntry("bedrock").EmbeddingFormat; format != "bedrock" {
		t.Errorf("bedrock embedding protocol = %q, want bedrock", format)
	}
	if format := FindEntry("github").EmbeddingFormat; format != "github-copilot" {
		t.Errorf("github embedding protocol = %q, want github-copilot", format)
	}
	// Every embedding registry entry the catalog carries must now execute.
	for _, e := range All() {
		if e.EmbeddingBaseURL != "" && !e.EmbeddingSupported() {
			t.Errorf("embedding provider %q is still not executable (%q)", e.ID, e.EmbeddingFormat)
		}
	}
	for _, e := range All() {
		if e.EmbeddingBaseURL != "" && !e.EmbeddingSupported() && !strings.Contains(e.EmbeddingUnsupportedReason, e.EmbeddingFormat) {
			t.Errorf("embedding provider %q lacks a family reason naming %q", e.ID, e.EmbeddingFormat)
		}
		if e.RerankBaseURL != "" && !e.RerankSupported() && !strings.Contains(e.RerankUnsupportedReason, e.RerankFormat) {
			t.Errorf("rerank provider %q lacks a family reason naming %q", e.ID, e.RerankFormat)
		}
		if e.ModerationBaseURL != "" && !e.ModerationSupported() && !strings.Contains(e.ModerationUnsupportedReason, e.ModerationFormat) {
			t.Errorf("moderation provider %q lacks a family reason naming %q", e.ID, e.ModerationFormat)
		}
	}

	// Every registry endpoint must carry a format the runtime recognises.
	for _, e := range All() {
		if e.EmbeddingBaseURL != "" && e.EmbeddingFormat == "" {
			t.Errorf("embedding provider %q has no format", e.ID)
		}
		if e.RerankBaseURL != "" && e.RerankFormat == "" {
			t.Errorf("rerank provider %q has no format", e.ID)
		}
		if e.ModerationBaseURL != "" && e.ModerationFormat == "" {
			t.Errorf("moderation provider %q has no format", e.ID)
		}
	}
}

func TestMusicOCRAndUpscaleFamiliesAreCatalogued(t *testing.T) {
	wantMusic := map[string]string{
		"elevenlabs": "elevenlabs-music", "vertex": "vertex-lyria", "fal-ai": "fal-ai-music",
		"kie": "kie-music", "udio": "udio-music", "minimax": "minimax-music",
		"comfyui": "comfyui", "syntx": "syntx-music", "gemini": "gemini-lyria",
	}
	for id, format := range wantMusic {
		e := FindEntry(id)
		if e == nil {
			t.Errorf("music provider %q missing from catalog", id)
			continue
		}
		if e.MusicFormat != format {
			t.Errorf("%s music protocol = %q, want %q", id, e.MusicFormat, format)
		}
		if !e.MusicSupported() {
			t.Errorf("%s music endpoint must be executable (format %q)", id, e.MusicFormat)
		}
		if !e.Compatible {
			t.Errorf("%s should be usable through its music endpoint", id)
		}
		if e.MusicUnsupportedReason != "" {
			t.Errorf("%s music still reports a reason: %q", id, e.MusicUnsupportedReason)
		}
	}

	// Each OCR provider is executable: Mistral has a registry endpoint, Azure
	// Document Intelligence and Vertex DeepSeek OCR take the caller's resource
	// endpoint.
	for id, format := range map[string]string{
		"mistral": "mistral", "azure-document-intelligence": "azure-di",
		"vertex-deepseek-ocr": "vertex-deepseek",
	} {
		e := FindEntry(id)
		if e == nil {
			t.Errorf("OCR provider %q missing from catalog", id)
			continue
		}
		if e.OCRFormat != format {
			t.Errorf("%s OCR protocol = %q, want %q", id, e.OCRFormat, format)
		}
		if !e.OCRSupported() {
			t.Errorf("%s OCR endpoint must be executable", id)
		}
	}

	for id, format := range map[string]string{
		"stability-ai": "stability-upscale", "topaz": "topaz-upscale", "syntx": "syntx-upscale",
	} {
		e := FindEntry(id)
		if e == nil || e.UpscaleFormat != format || !e.UpscaleSupported() {
			t.Errorf("%s upscale must be executable with protocol %q: %+v", id, format, e)
		}
	}

	// Adobe Firefly's upscale runs through the Firefly web session's ARP/blob
	// upload handshake, which GoRoute does not implement. The row must say so
	// rather than pretend to be executable.
	firefly := FindEntry("adobe-firefly")
	if firefly == nil {
		t.Fatal("adobe-firefly missing from catalog")
	}
	if firefly.UpscaleSupported() {
		t.Error("adobe-firefly upscale cannot be executable without the ARP upload flow")
	}
	if !strings.Contains(firefly.UpscaleUnsupportedReason, "adobe-firefly-upscale") {
		t.Errorf("adobe-firefly upscale reason must name its protocol: %q", firefly.UpscaleUnsupportedReason)
	}
}

func TestAPIBaseURLHealsMarketingHomepages(t *testing.T) {
	if got := APIBaseURL("groq", "https://groq.com"); got != "https://api.groq.com/openai/v1" {
		t.Errorf("homepage URL was not healed: %q", got)
	}
	if got := APIBaseURL("groq", ""); got != "https://api.groq.com/openai/v1" {
		t.Errorf("empty URL did not fall back to catalog: %q", got)
	}
	custom := "https://my-proxy.internal/v1"
	if got := APIBaseURL("groq", custom); got != custom {
		t.Errorf("custom endpoint was overwritten: %q", got)
	}
}

func TestOpenAICompatibleGatewayRowsAreExecutable(t *testing.T) {
	// These are the providers upstream serves through its default
	// OpenAI-compatible executor. Each one must be executable with the same
	// base URL / auth / path quirk, or state that its endpoint is caller-supplied.
	wantBase := map[string]string{
		"9router":            "http://127.0.0.1:20130/v1",
		"atlascloud":         "https://api.atlascloud.ai/v1",
		"clarifai":           "https://api.clarifai.com/v2/ext/openai/v1",
		"cliproxyapi":        "http://127.0.0.1:8317/v1",
		"datarobot":          "https://app.datarobot.com",
		"empower":            "https://app.empower.dev/api/v1",
		"fenayai":            "https://fenayai.com/v1",
		"kimi-coding-apikey": "https://api.kimi.com/coding/v1",
		"oci":                "https://inference.generativeai.us-chicago-1.oci.oraclecloud.com/openai/v1",
		"thebai":             "https://api.theb.ai/v1",
		"watsonx":            "https://ca-tor.ml.cloud.ibm.com/ml/gateway/v1",
		"gitlab":             "https://gitlab.com/api/v4/code_suggestions",
	}
	needsBase := []string{"360ai", "azure-ai", "azure-openai", "getgoapi", "laozhang", "nomic", "piapi", "sap", "vertex-partner"}
	kinds := map[string]string{
		"azure-openai": "azure-openai", "azure-ai": "azure-ai", "datarobot": "datarobot",
		"sap": "sap", "watsonx": "watsonx", "oci": "oci", "vertex-partner": "vertex",
		"gitlab": "gitlab",
	}

	for id, base := range wantBase {
		e := FindEntry(id)
		if e == nil {
			t.Errorf("%s missing from catalog", id)
			continue
		}
		if !e.Compatible {
			t.Errorf("%s should be executable", id)
		}
		if e.BaseURL != base {
			t.Errorf("%s BaseURL = %q, want %q", id, e.BaseURL, base)
		}
	}
	for _, id := range needsBase {
		e := FindEntry(id)
		if e == nil {
			t.Errorf("%s missing from catalog", id)
			continue
		}
		if !e.Compatible || !e.NeedsBaseURL {
			t.Errorf("%s should be executable behind a configured base URL (compatible=%v needsBase=%v)", id, e.Compatible, e.NeedsBaseURL)
		}
		if e.BaseURL != "" {
			t.Errorf("%s should not invent a fixed endpoint, got %q", id, e.BaseURL)
		}
		if !strings.Contains(e.CredentialRequirement(), "configured base URL") {
			t.Errorf("%s needs a precise configured-URL reason: %q", id, e.CredentialRequirement())
		}
	}
	for id, kind := range kinds {
		if e := FindEntry(id); e == nil || e.APIKind != kind {
			t.Errorf("%s APIKind = %q, want %q", id, e.APIKind, kind)
		}
	}
	if e := FindEntry("clarifai"); e == nil || e.AuthHeader != "authorization-key" {
		t.Errorf("clarifai must authenticate with Authorization: Key")
	}
	if e := FindEntry("azure-openai"); e == nil || e.AuthHeader != "api-key" {
		t.Errorf("azure-openai must authenticate with the api-key header")
	}
	if e := FindEntry("gitlab"); e == nil || e.Type != "gitlab" {
		t.Errorf("gitlab must use the GitLab Code Suggestions adapter")
	}
}

// OAuth rows that upstream executes on an ordinary HTTP wire are executable
// here too: Kimi Code on Anthropic Messages, GitLab Duo on the Code Suggestions
// endpoint, and the v0 web session on its cookie-authenticated chat POST.
func TestOAuthAndWebRowsExecuteOnDeclaredWires(t *testing.T) {
	cases := []struct{ id, typ, base, auth string }{
		{"kimi-coding", "anthropic", "https://api.kimi.com/coding/v1/messages?beta=true", "x-api-key"},
		{"gitlab-duo", "gitlab", "https://gitlab.com/api/v4/code_suggestions", "bearer"},
		{"v0-vercel-web", "web-cookie", "https://v0.dev/api/chat", "cookie"},
		{"venice-web", "venice", "https://outerface.venice.ai/api/inference/chat", "cookie"},
	}
	for _, want := range cases {
		e := FindEntry(want.id)
		if e == nil {
			t.Errorf("%s missing from catalog", want.id)
			continue
		}
		if !e.Compatible || !e.Supported() {
			t.Errorf("%s must be executable, got compatible=%v supported=%v", want.id, e.Compatible, e.Supported())
		}
		if e.UnsupportedReason != "" {
			t.Errorf("%s still carries an unsupported reason: %q", want.id, e.UnsupportedReason)
		}
		if e.Type != want.typ || e.BaseURL != want.base || e.AuthHeader != want.auth {
			t.Errorf("%s wire = %s %q %q, want %s %q %q", want.id, e.Type, e.BaseURL, e.AuthHeader, want.typ, want.base, want.auth)
		}
	}
}

// Bedrock is a native adapter now: Converse over SigV4 (or a Bedrock API key),
// not an OpenAI-compatible endpoint and not a rejection.
func TestBedrockChatRowIsExecutable(t *testing.T) {
	e := FindEntry("bedrock")
	if e == nil {
		t.Fatal("bedrock missing from catalog")
	}
	if !e.Compatible || !e.Supported() || e.Type != "bedrock" {
		t.Fatalf("bedrock must execute through the Converse adapter: %+v", e)
	}
	if e.UnsupportedReason != "" {
		t.Errorf("bedrock still carries an unsupported reason: %q", e.UnsupportedReason)
	}
	if e.AuthHeader != "bearer" {
		t.Errorf("bedrock auth header = %q, want the Bedrock API key bearer scheme", e.AuthHeader)
	}
	// The regional host has no fixed URL, so rows must not invent one.
	if e.BaseURL != "" {
		t.Errorf("bedrock must resolve its endpoint regionally, got base %q", e.BaseURL)
	}
}

func TestCatalogReachesParityThreshold(t *testing.T) {
	entries, executable := 0, 0
	for _, e := range ProviderRegistry {
		entries++
		if e.Compatible {
			executable++
		}
	}
	if entries != 424 {
		t.Errorf("upstream registry has %d rows, want 424", entries)
	}
	if executable < 423 {
		t.Errorf("only %d of %d upstream rows are executable, want at least 423", executable, entries)
	}

	// TypeSafe is decisions-only, but it is executable: /v1/systemone forwards
	// its native wire, exactly as upstream's decisions route does.
	if e := FindEntry("typesafe"); e == nil || !e.Compatible || !e.Supported() {
		t.Errorf("typesafe must execute through /v1/systemone, got %+v", e)
	} else {
		if e.Type != "systemone" || e.BaseURL != "https://api.typesafe.ai" || e.AuthHeader != "bearer" {
			t.Errorf("typesafe wire = type %q base %q auth %q", e.Type, e.BaseURL, e.AuthHeader)
		}
		if e.UnsupportedReason != "" {
			t.Errorf("typesafe still carries a reason: %q", e.UnsupportedReason)
		}
	}

	// SubQ is decisions-only like TypeSafe: /v1/systemone forwards its single
	// model to api.subq.ai, never to a chat executor.
	if e := FindEntry("subq"); e == nil || !e.Compatible || !e.Supported() {
		t.Errorf("subq must execute through /v1/systemone, got %+v", e)
	} else if e.Type != "systemone" || e.BaseURL != "https://api.subq.ai/v1/systemone" ||
		e.AuthHeader != "bearer" {
		t.Errorf("subq wire = type %q base %q auth %q", e.Type, e.BaseURL, e.AuthHeader)
	}

	// Registry header maps travel with every request (upstream sends them on
	// the default executor): funding selectors, editor tags, product tags.
	headers := map[string]map[string]string{
		"meldport":     {"X-Meldport-Funding": "promo"},
		"kilocode":     {"X-KILOCODE-EDITORNAME": "GoRoute"},
		"megabrain":    {"X-KILOCODE-EDITORNAME": "GoRoute", "X-KILOCODE-FEATURE": "goroute"},
		"openrouter":   {"HTTP-Referer": "https://endpoint-proxy.local", "X-Title": "Endpoint Proxy"},
		"codebuddy-cn": {"X-Product": "SaaS", "User-Agent": "CLI/2.108.1 CodeBuddy/2.108.1"},
	}
	for id, want := range headers {
		e := FindEntry(id)
		if e == nil {
			t.Errorf("%s missing from the catalog", id)
			continue
		}
		for k, v := range want {
			if e.Headers[k] != v {
				t.Errorf("%s header %s = %q, want %q", id, k, e.Headers[k], v)
			}
		}
	}

	// One rejection remains: Google Flow needs a headed-browser reCAPTCHA
	// session (upstream probed the wire and disabled the executor, #10285),
	// which is a transport barrier rather than an unfinished port.
	var rejected []string
	for _, e := range ProviderRegistry {
		if e.Compatible {
			continue
		}
		rejected = append(rejected, e.ID)
		if e.ID == "googleflow" {
			// The rejection must cite upstream's own evidence, not an assertion.
			for _, evidence := range []string{"browser", "googleFlowHandler.ts", "videoRegistry.ts", "10285"} {
				if !strings.Contains(strings.ToLower(e.UnsupportedReason), strings.ToLower(evidence)) {
					t.Errorf("googleflow reason must cite %q, got %q", evidence, e.UnsupportedReason)
				}
			}
			continue
		}
		t.Errorf("unexpected rejection %q: %s", e.ID, e.UnsupportedReason)
	}
	if len(rejected) != 1 {
		t.Errorf("remaining rejections = %v, want only googleflow", rejected)
	}
	// Every remaining rejection must name the actual transport barrier.
	for _, e := range ProviderRegistry {
		if e.Compatible {
			continue
		}
		if e.UnsupportedReason == "" {
			t.Errorf("rejected provider %q (%s/%s) has no transport-specific reason", e.ID, e.Category, e.Type)
		}
	}
}

func TestSearchDeduplicates(t *testing.T) {
	seen := map[string]bool{}
	for _, e := range Search("") {
		if seen[e.ID] {
			t.Fatalf("Search returned duplicate ID %q", e.ID)
		}
		seen[e.ID] = true
	}
}

func TestAPIKeyEntriesRequireAPIKeyCredential(t *testing.T) {
	for _, e := range ProviderRegistry {
		if e.ID == "aihorde" {
			continue
		}
		if e.AuthType == "apikey" && e.Credential == "none" {
			t.Errorf("provider %q has auth_type=apikey but credential=none", e.ID)
		}
		if strings.Contains(strings.ToLower(e.Description), "omniroute") {
			t.Errorf("provider %q description leaks omniroute branding: %q", e.ID, e.Description)
		}
		if strings.Contains(strings.ToLower(e.Website), "omniroute") {
			t.Errorf("provider %q website leaks omniroute tag: %q", e.ID, e.Website)
		}
	}
}
