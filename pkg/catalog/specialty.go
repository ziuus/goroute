package catalog

// ModerationFormats are the wire protocols pkg/moderation can execute. Both
// providers in OmniRoute's moderation registry speak the OpenAI moderations
// shape: POST {model, input}, JSON verdict returned as-is.
var ModerationFormats = map[string]bool{
	"openai": true,
}

// EmbeddingFormats are the wire protocols pkg/embedding can execute.
var EmbeddingFormats = map[string]bool{
	"openai":         true, // OpenAI-compatible /embeddings, body and reply relayed
	"cohere":         true, // Cohere v2 /embed: texts + embedding_types, float matrix back
	"clova":          true, // Clova Studio v2: one text per call, merged into one list
	"bedrock":        true, // Bedrock InvokeModel per family, SigV4 or API-key bearer auth
	"github-copilot": true, // Copilot token exchanged from the GitHub OAuth token
}

// RerankFormats are the wire protocols pkg/rerank can execute.
var RerankFormats = map[string]bool{
	"cohere":    true, // Cohere-shaped /rerank, relayed verbatim
	"nvidia":    true, // query/passages request, rankings reply
	"voyage":    true, // top_k request, data[] reply with positional indices
	"deepinfra": true, // model in path, positional scores[] reply
}

func ModerationFormatSupported(format string) bool { return ModerationFormats[format] }

func EmbeddingFormatSupported(format string) bool { return EmbeddingFormats[format] }

func RerankFormatSupported(format string) bool { return RerankFormats[format] }
