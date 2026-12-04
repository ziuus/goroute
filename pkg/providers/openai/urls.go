package openai

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// defaultAzureAPIVersion mirrors OmniRoute's AzureOpenAIExecutor default.
const defaultAzureAPIVersion = "2024-12-01-preview"

var (
	azureOpenAIDeploymentSuffix = regexp.MustCompile(`(?i)/openai/deployments/[^/]+/chat/completions[^/]*$`)
	dataRobotDeploymentPath     = regexp.MustCompile(`(?i)/api/v2/deployments/[^/]+$`)
)

// ChatEndpoint builds the upstream chat-completions URL for a provider's API
// kind. The kinds mirror OmniRoute's per-provider normalizers:
//
//	azure-openai  deployment path plus api-version query, api-key header
//	azure-ai      Foundry /openai/v1 or classic deployment path
//	datarobot     LLM Gateway path or a deployment chat path
//	sap           AI Core deployment URL plus AI-Resource-Group
//	watsonx       /ml/gateway/v1 base
//	oci           /openai/v1 base
//	vertex        caller-configured OpenAI-compatible endpoint
//	(default)     <base>/chat/completions
//
// It also returns headers the request needs besides auth.
func ChatEndpoint(kind, baseURL, model string) (string, map[string]string, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return "", nil, fmt.Errorf("provider has no endpoint: configure its base URL")
	}

	switch kind {
	case "azure-openai":
		base = normalizeAzureOpenAIBase(base)
		if base == "" {
			return "", nil, fmt.Errorf("azure-openai requires the resource endpoint (https://<resource>.openai.azure.com)")
		}
		return fmt.Sprintf("%s/openai/deployments/%s/chat/completions?api-version=%s",
			base, url.PathEscape(model), url.QueryEscape(defaultAzureAPIVersion)), nil, nil
	case "azure-ai":
		return buildAzureAIURL(base, model), nil, nil
	case "datarobot":
		return buildDataRobotURL(base), nil, nil
	case "watsonx":
		return normalizeWatsonxBase(base) + "/chat/completions", nil, nil
	case "oci":
		return normalizeOCIBase(base) + "/chat/completions", nil, nil
	case "sap":
		return strings.TrimSuffix(base, "/chat/completions") + "/chat/completions",
			map[string]string{"AI-Resource-Group": "default"}, nil
	case "vertex":
		return base + "/chat/completions", nil, nil
	default:
		return base + "/chat/completions", nil, nil
	}
}

// ModelsEndpoint builds the upstream model-list URL for a provider's API kind.
func ModelsEndpoint(kind, baseURL string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return "", fmt.Errorf("provider has no endpoint: configure its base URL")
	}
	switch kind {
	case "azure-openai":
		base = normalizeAzureOpenAIBase(base)
		if base == "" {
			return "", fmt.Errorf("azure-openai requires the resource endpoint")
		}
		return base + "/openai/models?api-version=" + url.QueryEscape(defaultAzureAPIVersion), nil
	case "azure-ai":
		return normalizeAzureAIBase(base) + "/models", nil
	case "watsonx":
		return normalizeWatsonxBase(base) + "/models", nil
	case "oci":
		return normalizeOCIBase(base) + "/models", nil
	case "sap":
		root := regexp.MustCompile(`(?i)/v2/lm/deployments/[^/]+$`).ReplaceAllString(
			strings.TrimSuffix(base, "/chat/completions"), "")
		return root + "/v2/lm/scenarios/foundation-models/models", nil
	default:
		return base + "/models", nil
	}
}

// normalizeAzureOpenAIBase strips /openai and any deployment chat suffix, like
// OmniRoute's normalizeAzureBaseUrl.
func normalizeAzureOpenAIBase(base string) string {
	base = regexp.MustCompile(`(?i)/openai$`).ReplaceAllString(base, "")
	base = azureOpenAIDeploymentSuffix.ReplaceAllString(base, "")
	return strings.TrimRight(base, "/")
}

// normalizeAzureAIBase mirrors OmniRoute's normalizeAzureAiBaseUrl.
func normalizeAzureAIBase(base string) string {
	lower := strings.ToLower(base)
	for _, suffix := range []string{"/chat/completions", "/responses", "/models"} {
		if strings.HasSuffix(lower, suffix) {
			return base[:len(base)-len(suffix)]
		}
	}
	if strings.HasSuffix(lower, "/openai/v1") || strings.HasSuffix(lower, "/v1") {
		return base
	}
	if strings.HasSuffix(lower, "/openai") {
		return base + "/v1"
	}
	if u, err := url.Parse(base); err == nil {
		host := strings.ToLower(u.Hostname())
		if (strings.HasSuffix(host, ".services.ai.azure.com") || strings.HasSuffix(host, ".openai.azure.com")) &&
			(u.Path == "" || u.Path == "/") {
			u.Path = "/openai/v1"
			return strings.TrimRight(u.String(), "/")
		}
	}
	return base
}

// isAzureClassic reports the classic (deployment-path) Azure surface, which is
// used when the host is an Azure endpoint without a /v1 path.
func isAzureClassic(base string) (string, bool) {
	u, err := url.Parse(base)
	if err != nil {
		return "", false
	}
	host := strings.ToLower(u.Hostname())
	path := strings.ToLower(u.Path)
	if strings.HasSuffix(host, ".openai.azure.com") || strings.HasSuffix(host, ".cognitiveservices.azure.com") {
		if !strings.Contains(path, "/v1") {
			return base, true
		}
	}
	return "", false
}

func buildAzureAIURL(base, model string) string {
	if classic, ok := isAzureClassic(base); ok {
		raw := normalizeAzureOpenAIBase(classic)
		return fmt.Sprintf("%s/openai/deployments/%s/chat/completions?api-version=%s",
			raw, url.PathEscape(model), url.QueryEscape(defaultAzureAPIVersion))
	}
	return normalizeAzureAIBase(base) + "/chat/completions"
}

// buildDataRobotURL mirrors OmniRoute's buildDataRobotChatUrl.
func buildDataRobotURL(base string) string {
	lower := strings.ToLower(base)
	if strings.HasSuffix(lower, "/chat/completions") {
		return base
	}
	if dataRobotDeploymentPath.MatchString(base) {
		return base + "/chat/completions"
	}
	if strings.HasSuffix(lower, "/api/v2/genai/llmgw") {
		return base + "/chat/completions/"
	}
	if strings.HasSuffix(lower, "/api/v2/genai/llmgw/chat") {
		return base + "/completions/"
	}
	if strings.Contains(lower, "/api/v2") {
		return base + "/genai/llmgw/chat/completions/"
	}
	return base + "/api/v2/genai/llmgw/chat/completions/"
}

// normalizeWatsonxBase mirrors OmniRoute's normalizeWatsonxBaseUrl.
func normalizeWatsonxBase(base string) string {
	stripped := stripChatSuffix(base, "/chat/completions", "/completions", "/embeddings", "/models")
	lower := strings.ToLower(stripped)
	if strings.HasSuffix(lower, "/ml/gateway/v1") {
		return stripped
	}
	if strings.HasSuffix(lower, "/ml/gateway") {
		return stripped + "/v1"
	}
	if u, err := url.Parse(stripped); err == nil {
		if u.Path == "" || u.Path == "/" {
			u.Path = "/ml/gateway/v1"
		} else if strings.HasSuffix(strings.ToLower(u.Path), "/ml/gateway") {
			u.Path += "/v1"
		}
		u.RawQuery = ""
		u.Fragment = ""
		return strings.TrimRight(u.String(), "/")
	}
	return stripped
}

// normalizeOCIBase mirrors OmniRoute's normalizeOciBaseUrl.
func normalizeOCIBase(base string) string {
	stripped := stripChatSuffix(base, "/chat/completions", "/responses", "/models")
	lower := strings.ToLower(stripped)
	if strings.HasSuffix(lower, "/openai/v1") {
		return stripped
	}
	if strings.HasSuffix(lower, "/openai") {
		return stripped + "/v1"
	}
	if u, err := url.Parse(stripped); err == nil {
		if u.Path == "" || u.Path == "/" {
			u.Path = "/openai/v1"
		} else if strings.HasSuffix(strings.ToLower(u.Path), "/openai") {
			u.Path += "/v1"
		}
		u.RawQuery = ""
		u.Fragment = ""
		return strings.TrimRight(u.String(), "/")
	}
	return stripped
}

func stripChatSuffix(base string, suffixes ...string) string {
	base = strings.TrimRight(base, "/")
	lower := strings.ToLower(base)
	for _, suffix := range suffixes {
		if strings.HasSuffix(lower, suffix) {
			return base[:len(base)-len(suffix)]
		}
	}
	return base
}
