package catalog

import (
	"net/url"
	"strings"
)

type CatalogEntry struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Type       string `json:"type"`     // "openai", "mistral", "antigravity", "kiro", "codex", "copilot", "cursor"
	Category   string `json:"category"` // "frontier", "inference", "gateway", "cloud", "asia", "local", "oauth"
	BaseURL    string `json:"base_url"`
	AuthType   string `json:"auth_type"` // "apikey", "oauth", "refresh_token", "none"
	AuthHeader string `json:"auth_header,omitempty"`
	// Headers are static headers OmniRoute's registry sends with every request
	// to this provider (editor names, product tags, funding selectors).
	Headers        map[string]string `json:"headers,omitempty"`
	Alias          string            `json:"alias,omitempty"`
	Website        string            `json:"website,omitempty"`
	Format         string            `json:"format,omitempty"`
	Executor       string            `json:"executor,omitempty"`
	APIKind        string            `json:"api_kind,omitempty"`       // OpenAI-compatible URL/auth quirk profile
	NeedsBaseURL   bool              `json:"needs_base_url,omitempty"` // caller must supply the resource endpoint
	Credential     string            `json:"credential,omitempty"`     // api_key, oauth, cookie, no-auth, cli
	AudioBaseURL   string            `json:"audio_base_url,omitempty"`
	AudioFormat    string            `json:"audio_format,omitempty"`
	ImageBaseURL   string            `json:"image_base_url,omitempty"`
	ImageStatusURL string            `json:"image_status_url,omitempty"`
	ImageProURL    string            `json:"image_pro_url,omitempty"`
	ImageFormat    string            `json:"image_format,omitempty"`
	VideoBaseURL   string            `json:"video_base_url,omitempty"`
	VideoStatusURL string            `json:"video_status_url,omitempty"`
	VideoFormat    string            `json:"video_format,omitempty"`
	// Specialty endpoints: a provider may serve chat and also expose one or
	// more of these families. Entries whose Type is one of the specialty types
	// are reached only through that endpoint.
	EmbeddingBaseURL     string   `json:"embedding_base_url,omitempty"`
	EmbeddingAuthHeader  string   `json:"embedding_auth_header,omitempty"`
	EmbeddingAuthType    string   `json:"embedding_auth_type,omitempty"`
	EmbeddingFormat      string   `json:"embedding_format,omitempty"`
	EmbeddingModels      []string `json:"embedding_models,omitempty"`
	RerankBaseURL        string   `json:"rerank_base_url,omitempty"`
	RerankAuthHeader     string   `json:"rerank_auth_header,omitempty"`
	RerankAuthType       string   `json:"rerank_auth_type,omitempty"`
	RerankFormat         string   `json:"rerank_format,omitempty"`
	RerankModels         []string `json:"rerank_models,omitempty"`
	ModerationBaseURL    string   `json:"moderation_base_url,omitempty"`
	ModerationAuthHeader string   `json:"moderation_auth_header,omitempty"`
	ModerationAuthType   string   `json:"moderation_auth_type,omitempty"`
	ModerationFormat     string   `json:"moderation_format,omitempty"`
	ModerationModels     []string `json:"moderation_models,omitempty"`
	MusicBaseURL         string   `json:"music_base_url,omitempty"`
	MusicStatusURL       string   `json:"music_status_url,omitempty"`
	MusicFormat          string   `json:"music_format,omitempty"`
	MusicModels          []string `json:"music_models,omitempty"`
	OCRBaseURL           string   `json:"ocr_base_url,omitempty"`
	OCRAuthHeader        string   `json:"ocr_auth_header,omitempty"`
	OCRAuthType          string   `json:"ocr_auth_type,omitempty"`
	OCRFormat            string   `json:"ocr_format,omitempty"`
	OCRModels            []string `json:"ocr_models,omitempty"`
	UpscaleBaseURL       string   `json:"upscale_base_url,omitempty"`
	UpscaleFormat        string   `json:"upscale_format,omitempty"`
	UpscaleModels        []string `json:"upscale_models,omitempty"`
	// UnsupportedReason names the transport barrier for a rejected row.
	UnsupportedReason string `json:"unsupported_reason,omitempty"`
	// Per-family reason for a declared-but-not-executable specialty endpoint.
	// A chat provider can be Compatible while one of its specialty endpoints is
	// not, so the family states its own missing mechanism.
	EmbeddingUnsupportedReason  string   `json:"embedding_unsupported_reason,omitempty"`
	RerankUnsupportedReason     string   `json:"rerank_unsupported_reason,omitempty"`
	ModerationUnsupportedReason string   `json:"moderation_unsupported_reason,omitempty"`
	MusicUnsupportedReason      string   `json:"music_unsupported_reason,omitempty"`
	OCRUnsupportedReason        string   `json:"ocr_unsupported_reason,omitempty"`
	UpscaleUnsupportedReason    string   `json:"upscale_unsupported_reason,omitempty"`
	Free                        bool     `json:"free,omitempty"`
	Compatible                  bool     `json:"compatible"` // GoRoute can execute this provider today
	Description                 string   `json:"description"`
	Models                      []string `json:"models,omitempty"`
}

// nativeTypes are provider types with a dedicated adapter in pkg/providers.
var nativeTypes = map[string]bool{
	"openai": true, "mistral": true, "anthropic": true, "antigravity": true,
	"kiro": true, "codex": true, "copilot": true, "cursor": true,
	"openai-responses": true, "web-cookie": true, "audio": true, "search": true,
	"image": true, "video": true, "embedding": true, "rerank": true,
	"moderation": true, "music": true, "ocr": true, "upscale": true,
	"gitlab": true, "bedrock": true, "venice": true, "auto": true, "fetch": true,
	"ws": true, "stdio": true, "task": true, "zed": true, "poe": true,
	"systemone": true,
}

// Supported reports whether GoRoute has an executor for this provider entry.
func (e CatalogEntry) Supported() bool {
	if !nativeTypes[e.Type] {
		return false
	}
	// Some OpenAI-compatible surfaces have no fixed endpoint: OmniRoute itself
	// requires the caller to supply the resource/deployment URL. They are
	// executable once that URL is configured.
	if e.NeedsBaseURL && (e.Type == "openai" || e.Type == "gitlab") {
		return true
	}
	// "auto" has no upstream of its own: GoRoute's router picks a configured
	// provider, which is exactly what OmniRoute's zero-config entry does.
	if e.Type == "auto" {
		return true
	}
	// Browser-session sockets and local app-servers carry their transport in
	// the endpoint scheme rather than an HTTP base URL.
	if e.Type == "ws" {
		return strings.HasPrefix(e.BaseURL, "ws://") || strings.HasPrefix(e.BaseURL, "wss://")
	}
	if e.Type == "stdio" {
		return strings.Contains(e.BaseURL, "://")
	}
	if e.Type == "search" {
		return e.BaseURL != ""
	}
	if e.Type == "audio" {
		return e.BaseURL != ""
	}
	if e.Type == "image" {
		return e.ImageBaseURL != "" && ImageFormatSupported(e.ImageFormat)
	}
	if e.Type == "video" {
		return e.VideoBaseURL != "" && VideoFormatSupported(e.VideoFormat)
	}
	if e.Type == "embedding" {
		return e.EmbeddingBaseURL != "" && EmbeddingFormatSupported(e.EmbeddingFormat)
	}
	if e.Type == "rerank" {
		return e.RerankBaseURL != "" && RerankFormatSupported(e.RerankFormat)
	}
	if e.Type == "moderation" {
		return e.ModerationBaseURL != "" && ModerationFormatSupported(e.ModerationFormat)
	}
	if e.Type == "music" {
		return e.MusicSupported()
	}
	if e.Type == "ocr" {
		return e.OCRSupported()
	}
	if e.Type == "upscale" {
		return e.UpscaleSupported()
	}
	if !strings.HasPrefix(e.BaseURL, "http://") && !strings.HasPrefix(e.BaseURL, "https://") {
		// Native adapters carry their own endpoints.
		return e.Type != "openai" && e.Type != "mistral" && e.Type != "openai-responses" && e.Type != "web-cookie"
	}
	return true
}

// specialtyRequirement names the exact mechanism a non-executable specialty
// entry is missing, so the reason is actionable rather than a bare protocol name.
func specialtyRequirement(family, format string) string {
	return "an API key and support for the \"" + format + "\" " + family + " protocol (not implemented)"
}

// EmbeddingSupported reports whether the embeddings endpoint of this entry can
// be executed today. A chat provider may be Compatible while its embedding
// endpoint is not, so the family is reported separately.
func (e CatalogEntry) EmbeddingSupported() bool {
	return e.EmbeddingBaseURL != "" && EmbeddingFormatSupported(e.EmbeddingFormat)
}

// RerankSupported reports whether the rerank endpoint of this entry can be
// executed today.
func (e CatalogEntry) RerankSupported() bool {
	return e.RerankBaseURL != "" && RerankFormatSupported(e.RerankFormat)
}

// ModerationSupported reports whether the moderation endpoint of this entry can
// be executed today.
func (e CatalogEntry) ModerationSupported() bool {
	return e.ModerationBaseURL != "" && ModerationFormatSupported(e.ModerationFormat)
}

// MusicSupported reports whether /v1/music/generations can execute this entry's
// declared music protocol. Music-only providers are reachable through this
// family even when they have no chat endpoint.
func (e CatalogEntry) MusicSupported() bool {
	return e.MusicBaseURL != "" && MusicFormatSupported(e.MusicFormat)
}

// OCRSupported reports whether /v1/ocr can execute this entry's declared OCR
// protocol. Azure Document Intelligence and Vertex DeepSeek OCR ship without a
// registry base URL because the caller supplies the resource/deployment
// endpoint; the family is executable once that endpoint is configured.
func (e CatalogEntry) OCRSupported() bool {
	return OCRFormatSupported(e.OCRFormat) && (e.OCRBaseURL != "" || OCRNeedsConfiguredBase(e.OCRFormat))
}

// UpscaleSupported reports whether /v1/images/upscale can execute this entry's
// declared upscale protocol.
func (e CatalogEntry) UpscaleSupported() bool {
	return e.UpscaleBaseURL != "" && UpscaleFormatSupported(e.UpscaleFormat)
}

// CredentialRequirement describes what the user must supply before an
// unsupported provider can be used.
func (e CatalogEntry) CredentialRequirement() string {
	if e.NeedsBaseURL && e.BaseURL == "" && e.Type != "image" && e.Type != "video" {
		return "an API key plus a configured base URL (the upstream has no fixed endpoint)"
	}
	if e.Type == "image" && !ImageFormatSupported(e.ImageFormat) && !e.imageFamilyExecutable() {
		return "an API key and support for the \"" + e.ImageFormat + "\" image protocol (not implemented)"
	}
	if e.Type == "video" && !VideoFormatSupported(e.VideoFormat) && !e.imageFamilyExecutable() {
		return "an API key and support for the \"" + e.VideoFormat + "\" video protocol (not implemented)"
	}
	if !e.MusicSupported() && e.MusicFormat != "" && !e.Compatible {
		return "support for the \"" + e.MusicFormat + "\" music protocol (not implemented)"
	}
	if e.Type == "embedding" && !EmbeddingFormatSupported(e.EmbeddingFormat) {
		return specialtyRequirement("embedding", e.EmbeddingFormat)
	}
	if e.Type == "rerank" && !RerankFormatSupported(e.RerankFormat) {
		return specialtyRequirement("rerank", e.RerankFormat)
	}
	if e.Type == "moderation" && !ModerationFormatSupported(e.ModerationFormat) {
		return specialtyRequirement("moderation", e.ModerationFormat)
	}
	if e.Type == "music" && !e.MusicSupported() {
		return specialtyRequirement("music", e.MusicFormat)
	}
	if e.Type == "ocr" && !e.OCRSupported() {
		return specialtyRequirement("OCR", e.OCRFormat)
	}
	if e.Type == "upscale" && !e.UpscaleSupported() {
		return specialtyRequirement("upscale", e.UpscaleFormat)
	}
	switch e.ID {
	case "bedrock":
		return "AWS credentials with SigV4 request signing"
	case "azure-openai", "azure-ai":
		return "an Azure API key plus its resource endpoint and deployment name"
	case "vertex":
		return "Google Cloud service-account credentials and a project/region"
	case "oci":
		return "OCI IAM credentials"
	case "sap":
		return "SAP AI Core credentials (client id/secret plus deployment id)"
	case "watsonx":
		return "IBM Cloud IAM credentials and a project id"
	}
	if e.Type == "web-cookie" && !strings.HasPrefix(e.BaseURL, "http") {
		return "a browser session cookie and WebSocket transport (not implemented)"
	}
	switch e.Credential {
	case "cookie":
		return "a browser session cookie"
	case "oauth":
		return "an OAuth sign-in / access token"
	case "cli":
		return "the provider's CLI login (local process)"
	case "none", "no-auth":
		return "no credential — its format is not implemented"
	default:
		return "an API key and a reachable endpoint"
	}
}

// imageFamilyExecutable reports whether one of the newer media families can
// execute this entry, so a row whose declared image/video protocol is missing
// is still not advertised as a broken reject when music/OCR/upscale works.
func (e CatalogEntry) imageFamilyExecutable() bool {
	return e.MusicSupported() || e.OCRSupported() || e.UpscaleSupported()
}

// All returns every provider definition, OmniRoute registry first, then any
// curated-only entries. Generated entries win on ID collisions because they
// carry the authoritative upstream API endpoint and auth header.
func All() []CatalogEntry {
	all := make([]CatalogEntry, 0, len(OmniRouteRegistry)+len(Registry))
	seen := make(map[string]bool, len(OmniRouteRegistry)+len(Registry))
	for _, e := range OmniRouteRegistry {
		if seen[e.ID] {
			continue
		}
		seen[e.ID] = true
		all = append(all, e.normalize())
	}
	for _, e := range Registry {
		if seen[e.ID] {
			continue
		}
		seen[e.ID] = true
		all = append(all, e.normalize())
	}
	return all
}

// normalize computes the derived compatibility flags and per-family reasons.
func (e CatalogEntry) normalize() CatalogEntry {
	e.Compatible = e.Compatible || e.Supported() || e.MusicSupported() || e.OCRSupported() || e.UpscaleSupported()
	if e.EmbeddingBaseURL != "" && !e.EmbeddingSupported() {
		e.EmbeddingUnsupportedReason = specialtyRequirement("embedding", e.EmbeddingFormat)
	}
	if e.RerankBaseURL != "" && !e.RerankSupported() {
		e.RerankUnsupportedReason = specialtyRequirement("rerank", e.RerankFormat)
	}
	if e.ModerationBaseURL != "" && !e.ModerationSupported() {
		e.ModerationUnsupportedReason = specialtyRequirement("moderation", e.ModerationFormat)
	}
	if e.MusicBaseURL != "" && !e.MusicSupported() {
		e.MusicUnsupportedReason = specialtyRequirement("music", e.MusicFormat)
	}
	if e.OCRBaseURL != "" && !e.OCRSupported() {
		e.OCRUnsupportedReason = specialtyRequirement("OCR", e.OCRFormat)
	}
	if e.UpscaleBaseURL != "" && !e.UpscaleSupported() {
		e.UpscaleUnsupportedReason = specialtyRequirement("upscale", e.UpscaleFormat)
	}
	return e
}

var Registry = []CatalogEntry{
	// ─── Frontier Labs ────────────────────────────────────────────────────────
	{
		ID:          "openai",
		Name:        "OpenAI",
		Type:        "openai",
		Category:    "frontier",
		BaseURL:     "https://api.openai.com/v1",
		AuthType:    "apikey",
		Description: "Official OpenAI GPT-4o, o1, o3, o3-mini models",
		Models:      []string{"gpt-4o", "gpt-4o-mini", "o1", "o3-mini", "gpt-4-turbo"},
	},
	{
		ID:          "anthropic",
		Name:        "Anthropic Direct",
		Type:        "openai",
		Category:    "frontier",
		BaseURL:     "https://api.anthropic.com/v1",
		AuthType:    "apikey",
		Description: "Official Anthropic Claude 3.7 Sonnet, 3.5 Sonnet, 3.5 Haiku",
		Models:      []string{"claude-3-7-sonnet-20250219", "claude-3-5-sonnet-20241022", "claude-3-5-haiku-20241022"},
	},
	{
		ID:          "gemini",
		Name:        "Google AI Studio (Gemini)",
		Type:        "openai",
		Category:    "frontier",
		BaseURL:     "https://generativelanguage.googleapis.com/v1beta/openai",
		AuthType:    "apikey",
		Description: "Google Gemini 2.5 Pro / Flash OpenAI-compatible endpoint",
		Models:      []string{"gemini-2.5-pro", "gemini-2.5-flash", "gemini-2.0-flash-exp"},
	},
	{
		ID:          "xai",
		Name:        "xAI (Grok)",
		Type:        "openai",
		Category:    "frontier",
		BaseURL:     "https://api.x.ai/v1",
		AuthType:    "apikey",
		Description: "Grok 2 / Grok 3 reasoning and vision models",
		Models:      []string{"grok-2-1212", "grok-2-vision-1212", "grok-beta"},
	},
	{
		ID:          "deepseek",
		Name:        "DeepSeek",
		Type:        "openai",
		Category:    "frontier",
		BaseURL:     "https://api.deepseek.com/v1",
		AuthType:    "apikey",
		Description: "DeepSeek V3 and DeepSeek R1 open-weights reasoning",
		Models:      []string{"deepseek-chat", "deepseek-reasoner"},
	},
	{
		ID:          "mistral",
		Name:        "Mistral AI",
		Type:        "mistral",
		Category:    "frontier",
		BaseURL:     "https://api.mistral.ai/v1",
		AuthType:    "apikey",
		Description: "Mistral Large, Codestral 2501, Pixtral Large, Ministral",
		Models:      []string{"mistral-large-latest", "codestral-latest", "pixtral-large-latest", "ministral-8b-latest"},
	},
	{
		ID:          "cohere",
		Name:        "Cohere",
		Type:        "openai",
		Category:    "frontier",
		BaseURL:     "https://api.cohere.com/v2",
		AuthType:    "apikey",
		Description: "Command R+ and Command R enterprise models",
		Models:      []string{"command-r-plus-08-2024", "command-r-08-2024"},
	},
	{
		ID:          "perplexity",
		Name:        "Perplexity AI",
		Type:        "openai",
		Category:    "frontier",
		BaseURL:     "https://api.perplexity.ai",
		AuthType:    "apikey",
		Description: "Sonar Reasoning, Sonar Pro search-grounded LLMs",
		Models:      []string{"sonar-reasoning", "sonar-pro", "sonar"},
	},

	// ─── Free & Subscription Multi-Account Clouds ─────────────────────────────
	{
		ID:          "kiro",
		Name:        "AWS Kiro / CodeWhisperer",
		Type:        "kiro",
		Category:    "oauth",
		BaseURL:     "https://codewhisperer.us-east-1.amazonaws.com",
		AuthType:    "refresh_token",
		Description: "Claude Sonnet 4.5, Haiku 4.5 & DeepSeek via AWS Builder ID OIDC with 1-click import",
		Models:      []string{"claude-sonnet-4.5", "claude-haiku-4.5", "deepseek-3.2", "qwen3-coder-next"},
	},
	{
		ID:          "antigravity",
		Name:        "Google Antigravity (Cloud Code)",
		Type:        "antigravity",
		Category:    "oauth",
		BaseURL:     "https://cloudcode-pa.googleapis.com",
		AuthType:    "oauth",
		Description: "Multi-account Google Cloud Code Assist OAuth PKCE pool with quota failover",
		Models:      []string{"gemini-pro-agent", "gemini-2.5-flash", "gemini-3.8-flash-high", "gpt-oss-120b-medium"},
	},

	{
		ID:          "codex",
		Name:        "OpenAI Codex CLI",
		Type:        "codex",
		Category:    "oauth",
		BaseURL:     "https://chatgpt.com/backend-anon/sentinel/chat-requirements",
		AuthType:    "oauth",
		Description: "OpenAI Codex CLI OAuth authentication with 1-click import from ~/.codex/auth.json",
		Models:      []string{"gpt-5.6-sol", "gpt-5.6-sol-ultra", "gpt-5.6-sol-high", "gpt-5.6-sol-medium", "gpt-5.5-sol", "o3-mini", "o1", "gpt-4o"},
	},
	{
		ID:          "copilot",
		Name:        "GitHub Copilot",
		Type:        "copilot",
		Category:    "oauth",
		BaseURL:     "https://api.githubcopilot.com",
		AuthType:    "oauth",
		Description: "GitHub Copilot subscription OAuth integration with 1-click import from ~/.config/github-copilot",
		Models:      []string{"gpt-4o", "claude-3.5-sonnet", "o1-preview", "o1-mini"},
	},
	{
		ID:          "cursor",
		Name:        "Cursor Pro / IDE",
		Type:        "cursor",
		Category:    "oauth",
		BaseURL:     "https://api2.cursor.sh",
		AuthType:    "oauth",
		Description: "Cursor Pro subscription OAuth credentials with 1-click import from ~/.config/cursor/auth.json",
		Models:      []string{"auto", "composer-2", "claude-4.6-sonnet-medium", "claude-4.6-opus-high-thinking-fast", "gpt-5.4-low-fast", "gpt-5.3-codex", "gemini-3.1-pro", "grok-4.6-medium"},
	},
	{
		ID:          "grok-cli",
		Name:        "xAI Grok CLI",
		Type:        "openai",
		Category:    "oauth",
		BaseURL:     "https://cli-chat-proxy.grok.com/v1",
		AuthType:    "oauth",
		Description: "xAI Grok CLI OAuth client with Grok 4.6, 4.5, and Composer 2.5",
		Models:      []string{"grok-4.6", "grok-4.5", "grok-composer-2.5-fast"},
	},
	{
		ID:          "kimi",
		Name:        "Moonshot Kimi AI",
		Type:        "openai",
		Category:    "asia",
		BaseURL:     "https://api.moonshot.cn/v1",
		AuthType:    "apikey",
		Description: "Moonshot AI Kimi K3, K2.7 Code, and long-context 128k models",
		Models:      []string{"kimi-k3", "kimi-k2.7-code", "kimi-k2.5", "moonshot-v1-128k", "moonshot-v1-32k", "moonshot-v1-8k"},
	},

	// ─── Ultra-Fast LPUs & High-Speed Inference ──────────────────────────────
	{
		ID:          "groq",
		Name:        "Groq LPU",
		Type:        "openai",
		Category:    "inference",
		BaseURL:     "https://api.groq.com/openai/v1",
		AuthType:    "apikey",
		Description: "Ultra-low latency LPU inference (500+ tok/s) for Llama 3.3, DeepSeek, Gemma",
		Models:      []string{"llama-3.3-70b-versatile", "llama-3.1-8b-instant", "deepseek-r1-distill-llama-70b"},
	},
	{
		ID:          "cerebras",
		Name:        "Cerebras",
		Type:        "openai",
		Category:    "inference",
		BaseURL:     "https://api.cerebras.ai/v1",
		AuthType:    "apikey",
		Description: "Wafer-scale high-throughput inference (2,000+ tokens/sec)",
		Models:      []string{"llama3.3-70b", "llama3.1-8b"},
	},
	{
		ID:          "sambanova",
		Name:        "SambaNova",
		Type:        "openai",
		Category:    "inference",
		BaseURL:     "https://api.sambanova.ai/v1",
		AuthType:    "apikey",
		Description: "High-speed SN40L full-precision open models",
		Models:      []string{"Meta-Llama-3.3-70B-Instruct", "DeepSeek-R1-Distill-Llama-70B"},
	},
	{
		ID:          "together",
		Name:        "Together AI",
		Type:        "openai",
		Category:    "inference",
		BaseURL:     "https://api.together.xyz/v1",
		AuthType:    "apikey",
		Description: "Fast serverless inference engine for leading open-source models",
		Models:      []string{"meta-llama/Llama-3.3-70B-Instruct-Turbo", "deepseek-ai/DeepSeek-V3", "deepseek-ai/DeepSeek-R1"},
	},
	{
		ID:          "fireworks",
		Name:        "Fireworks AI",
		Type:        "openai",
		Category:    "inference",
		BaseURL:     "https://api.fireworks.ai/inference/v1",
		AuthType:    "apikey",
		Description: "Production-speed compound AI inference platform",
		Models:      []string{"accounts/fireworks/models/llama-v3p3-70b-instruct", "accounts/fireworks/models/deepseek-v3"},
	},
	{
		ID:          "nvidia",
		Name:        "NVIDIA NIM",
		Type:        "openai",
		Category:    "inference",
		BaseURL:     "https://integrate.api.nvidia.com/v1",
		AuthType:    "apikey",
		Description: "NVIDIA NIM microservices & hosted GPU models (Llama, DeepSeek, Nemotron)",
		Models:      []string{"meta/llama-3.3-70b-instruct", "deepseek-ai/deepseek-r1", "nvidia/llama-3.1-nemotron-70b-instruct"},
	},
	{
		ID:          "deepinfra",
		Name:        "DeepInfra",
		Type:        "openai",
		Category:    "inference",
		BaseURL:     "https://api.deepinfra.com/v1/openai",
		AuthType:    "apikey",
		Description: "Pay-as-you-go serverless inference for LLMs and embeddings",
		Models:      []string{"meta-llama/Meta-Llama-3.3-70B-Instruct", "deepseek-ai/DeepSeek-V3"},
	},
	{
		ID:          "hyperbolic",
		Name:        "Hyperbolic",
		Type:        "openai",
		Category:    "inference",
		BaseURL:     "https://api.hyperbolic.xyz/v1",
		AuthType:    "apikey",
		Description: "Decentralized GPU cluster open model inference",
		Models:      []string{"deepseek-ai/DeepSeek-V3", "meta-llama/Llama-3.3-70B-Instruct"},
	},
	{
		ID:          "nebius",
		Name:        "Nebius AI Studio",
		Type:        "openai",
		Category:    "inference",
		BaseURL:     "https://api.studio.nebius.ai/v1",
		AuthType:    "apikey",
		Description: "NVIDIA H100/H200 cloud inference with ultra-fast TTFT",
		Models:      []string{"meta-llama/Meta-Llama-3.3-70B-Instruct", "deepseek-ai/DeepSeek-R1"},
	},
	{
		ID:          "cloudflare",
		Name:        "Cloudflare Workers AI",
		Type:        "openai",
		Category:    "inference",
		BaseURL:     "https://api.cloudflare.com/client/v4/accounts/{account_id}/ai/v1",
		AuthType:    "apikey",
		Description: "Serverless edge GPU inference on Cloudflare global network",
		Models:      []string{"@cf/meta/llama-3.3-70b-instruct", "@cf/deepseek-ai/deepseek-r1-distill-qwen-32b"},
	},
	{
		ID:          "replicate",
		Name:        "Replicate",
		Type:        "openai",
		Category:    "inference",
		BaseURL:     "https://api.replicate.com/v1",
		AuthType:    "apikey",
		Description: "Serverless cloud execution for open-source AI models",
		Models:      []string{"meta/meta-llama-3-70b-instruct"},
	},
	{
		ID:          "lambda",
		Name:        "Lambda Labs",
		Type:        "openai",
		Category:    "inference",
		BaseURL:     "https://api.lambdalabs.com/v1",
		AuthType:    "apikey",
		Description: "Low-cost high-performance GPU cloud inference",
		Models:      []string{"hermes-3-llama-3.1-405b"},
	},
	{
		ID:          "runpod",
		Name:        "RunPod Serverless",
		Type:        "openai",
		Category:    "inference",
		BaseURL:     "https://api.runpod.ai/v2/{endpoint_id}/openai/v1",
		AuthType:    "apikey",
		Description: "Custom serverless vLLM endpoints on RunPod GPUs",
		Models:      []string{"default"},
	},

	// ─── Multi-Model Gateways & Routers ──────────────────────────────────────
	{
		ID:          "openrouter",
		Name:        "OpenRouter",
		Type:        "openai",
		Category:    "gateway",
		BaseURL:     "https://openrouter.ai/api/v1",
		AuthType:    "apikey",
		Description: "Universal gateway aggregating 250+ models with smart fallbacks",
		Models:      []string{"anthropic/claude-3.7-sonnet", "openai/gpt-4o", "deepseek/deepseek-r1"},
	},
	{
		ID:          "tokenrouter",
		Name:        "TokenRouter",
		Type:        "openai",
		Category:    "gateway",
		BaseURL:     "https://api.tokenrouter.io/v1",
		AuthType:    "apikey",
		Description: "High-performance AI model routing gateway",
		Models:      []string{"gpt-4o", "claude-3-5-sonnet", "deepseek-chat"},
	},
	{
		ID:          "agentrouter",
		Name:        "AgentRouter",
		Type:        "openai",
		Category:    "gateway",
		BaseURL:     "https://api.agentrouter.org/v1",
		AuthType:    "apikey",
		Description: "Dedicated proxy for Claude Code, Codex, and coding CLI agents",
		Models:      []string{"gpt-5.6-sol", "gpt-6-astra", "claude-3-7-sonnet"},
	},
	{
		ID:          "apinexbond",
		Name:        "ApinexBond",
		Type:        "openai",
		Category:    "gateway",
		BaseURL:     "https://api.apinex.bond/v1",
		AuthType:    "apikey",
		Description: "Multi-provider AI endpoint bridge",
		Models:      []string{"gpt-4o", "claude-3-5-sonnet"},
	},
	{
		ID:          "portkey",
		Name:        "Portkey AI Gateway",
		Type:        "openai",
		Category:    "gateway",
		BaseURL:     "https://api.portkey.ai/v1",
		AuthType:    "apikey",
		Description: "Enterprise AI gateway with rate-limiting, retries, and logging",
		Models:      []string{"gpt-4o"},
	},
	{
		ID:          "helicone",
		Name:        "Helicone Gateway",
		Type:        "openai",
		Category:    "gateway",
		BaseURL:     "https://oai.hconeai.com/v1",
		AuthType:    "apikey",
		Description: "Open-source LLM observability proxy and gateway",
		Models:      []string{"gpt-4o"},
	},

	// ─── Asia & Global Open Weights ──────────────────────────────────────────
	{
		ID:          "siliconflow",
		Name:        "SiliconFlow",
		Type:        "openai",
		Category:    "asia",
		BaseURL:     "https://api.siliconflow.cn/v1",
		AuthType:    "apikey",
		Description: "High-concurrency platform for Qwen, DeepSeek, and Llama",
		Models:      []string{"deepseek-ai/DeepSeek-V3", "deepseek-ai/DeepSeek-R1", "Qwen/Qwen2.5-72B-Instruct"},
	},
	{
		ID:          "dashscope",
		Name:        "Alibaba DashScope (Qwen)",
		Type:        "openai",
		Category:    "asia",
		BaseURL:     "https://dashscope.aliyuncs.com/compatible-mode/v1",
		AuthType:    "apikey",
		Description: "Official Alibaba Cloud Qwen 2.5, Qwen Coder, and QwQ reasoning models",
		Models:      []string{"qwen-max", "qwen-plus", "qwen-turbo", "qwen2.5-coder-32b-instruct", "qwq-32b-preview"},
	},
	{
		ID:          "zhipu",
		Name:        "Zhipu AI (GLM)",
		Type:        "openai",
		Category:    "asia",
		BaseURL:     "https://open.bigmodel.cn/api/paas/v4",
		AuthType:    "apikey",
		Description: "GLM-4 Plus and GLM-4 Flash frontier series",
		Models:      []string{"glm-4-plus", "glm-4-flash", "glm-4-long"},
	},
	{
		ID:          "moonshot",
		Name:        "Moonshot AI (Kimi)",
		Type:        "openai",
		Category:    "asia",
		BaseURL:     "https://api.moonshot.cn/v1",
		AuthType:    "apikey",
		Description: "Kimi long-context 128k/200k chat models",
		Models:      []string{"moonshot-v1-8k", "moonshot-v1-32k", "moonshot-v1-128k"},
	},
	{
		ID:          "yi",
		Name:        "01.AI (Yi)",
		Type:        "openai",
		Category:    "asia",
		BaseURL:     "https://api.lingyiwanwu.com/v1",
		AuthType:    "apikey",
		Description: "Yi-Lightning, Yi-Large, and Yi-Medium by Kai-Fu Lee's 01.AI",
		Models:      []string{"yi-lightning", "yi-large", "yi-medium"},
	},
	{
		ID:          "minimax",
		Name:        "MiniMax",
		Type:        "openai",
		Category:    "asia",
		BaseURL:     "https://api.minimax.chat/v1",
		AuthType:    "apikey",
		Description: "ABAB 6.5s and MiniMax Text-01 models",
		Models:      []string{"abab6.5s-chat", "MiniMax-Text-01"},
	},
	{
		ID:          "stepfun",
		Name:        "StepFun (Step)",
		Type:        "openai",
		Category:    "asia",
		BaseURL:     "https://api.stepfun.com/v1",
		AuthType:    "apikey",
		Description: "Step-2 and Step-1V large multimodal models",
		Models:      []string{"step-2-16k", "step-1-8k"},
	},
	{
		ID:          "novita",
		Name:        "Novita AI",
		Type:        "openai",
		Category:    "asia",
		BaseURL:     "https://api.novita.ai/v3/openai",
		AuthType:    "apikey",
		Description: "High-speed API hosting DeepSeek, Llama, and Qwen",
		Models:      []string{"deepseek/deepseek-r1", "meta-llama/llama-3.3-70b-instruct"},
	},
	{
		ID:          "upstage",
		Name:        "Upstage AI",
		Type:        "openai",
		Category:    "asia",
		BaseURL:     "https://api.upstage.ai/v1/solar",
		AuthType:    "apikey",
		Description: "Solar Mini and Solar Pro specialized models",
		Models:      []string{"solar-pro", "solar-mini"},
	},

	// ─── Local & Self-Hosted Engines ─────────────────────────────────────────
	{
		ID:          "ollama",
		Name:        "Ollama (Local)",
		Type:        "openai",
		Category:    "local",
		BaseURL:     "http://localhost:11434/v1",
		AuthType:    "none",
		Description: "Zero-config local model runner on port 11434",
		Models:      []string{"llama3.3", "deepseek-r1", "qwen2.5-coder", "mistral"},
	},
	{
		ID:          "lmstudio",
		Name:        "LM Studio (Local)",
		Type:        "openai",
		Category:    "local",
		BaseURL:     "http://localhost:1234/v1",
		AuthType:    "none",
		Description: "Desktop GUI with embedded OpenAI-compatible server on port 1234",
		Models:      []string{"loaded-model"},
	},
	{
		ID:          "vllm",
		Name:        "vLLM Engine",
		Type:        "openai",
		Category:    "local",
		BaseURL:     "http://localhost:8000/v1",
		AuthType:    "none",
		Description: "Production PagedAttention high-throughput serving engine",
		Models:      []string{"default"},
	},
	{
		ID:          "llamacpp",
		Name:        "llama.cpp Server",
		Type:        "openai",
		Category:    "local",
		BaseURL:     "http://localhost:8080/v1",
		AuthType:    "none",
		Description: "Ultra-lean native C++ GGUF inference server",
		Models:      []string{"default"},
	},
	{
		ID:          "localai",
		Name:        "LocalAI",
		Type:        "openai",
		Category:    "local",
		BaseURL:     "http://localhost:8080/v1",
		AuthType:    "none",
		Description: "Drop-in self-hosted OpenAI alternative for CPU and GPU",
		Models:      []string{"default"},
	},
	{
		ID:          "jan",
		Name:        "Jan Desktop",
		Type:        "openai",
		Category:    "local",
		BaseURL:     "http://localhost:1337/v1",
		AuthType:    "none",
		Description: "Open-source desktop LLM runner with local API on port 1337",
		Models:      []string{"default"},
	},
	{
		ID:          "sglang",
		Name:        "SGLang Server",
		Type:        "openai",
		Category:    "local",
		BaseURL:     "http://localhost:30000/v1",
		AuthType:    "none",
		Description: "Fast serving framework for complex LLM programs and reasoning models",
		Models:      []string{"default"},
	},

	// ─── Embeddings & Search Specialists ─────────────────────────────────────
	{
		ID:          "voyage",
		Name:        "Voyage AI",
		Type:        "openai",
		Category:    "inference",
		BaseURL:     "https://api.voyageai.com/v1",
		AuthType:    "apikey",
		Description: "State-of-the-art embedding and reranker models for RAG",
		Models:      []string{"voyage-3", "voyage-3-lite", "voyage-code-3"},
	},
	{
		ID:          "jina",
		Name:        "Jina AI",
		Type:        "openai",
		Category:    "inference",
		BaseURL:     "https://api.jina.ai/v1",
		AuthType:    "apikey",
		Description: "Search foundation models, embeddings, and rerankers",
		Models:      []string{"jina-embeddings-v3", "jina-reranker-v2-base-multilingual"},
	},
}

// APIBaseURL returns the endpoint to use for a provider. A configured value is
// kept unless it is the provider's marketing homepage (no path, same host as
// the website), which is what earlier catalog versions saved by mistake.
func APIBaseURL(id, configured string) string {
	entry := FindEntry(id)
	if entry == nil || entry.BaseURL == "" {
		return configured
	}
	if configured == "" {
		return entry.BaseURL
	}
	saved, err := url.Parse(configured)
	if err != nil || (saved.Path != "" && saved.Path != "/") {
		return configured
	}
	if entry.Website != "" {
		if site, err := url.Parse(entry.Website); err == nil && strings.EqualFold(saved.Host, site.Host) {
			return entry.BaseURL
		}
	}
	return configured
}

// FindEntry looks up a provider preset by ID, alias or name.
func FindEntry(query string) *CatalogEntry {
	q := strings.ToLower(strings.TrimSpace(query))
	all := All()
	for i := range all {
		if strings.ToLower(all[i].ID) == q || strings.ToLower(all[i].Alias) == q || strings.ToLower(all[i].Name) == q {
			return &all[i]
		}
	}
	return nil
}

// Search returns entries matching a keyword, de-duplicated by ID.
func Search(keyword string) []CatalogEntry {
	all := All()
	if keyword == "" {
		return all
	}
	q := strings.ToLower(keyword)
	var matches []CatalogEntry
	for _, entry := range all {
		if strings.Contains(strings.ToLower(entry.ID), q) ||
			strings.Contains(strings.ToLower(entry.Name), q) ||
			strings.Contains(strings.ToLower(entry.Description), q) ||
			strings.Contains(strings.ToLower(entry.Category), q) ||
			strings.Contains(strings.ToLower(entry.Alias), q) {
			matches = append(matches, entry)
		}
	}
	return matches
}
