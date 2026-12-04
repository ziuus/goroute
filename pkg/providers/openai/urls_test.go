package openai

import (
	"net/http"
	"testing"
)

func TestChatEndpointMirrorsOmniRouteNormalizers(t *testing.T) {
	tests := []struct {
		name  string
		kind  string
		base  string
		model string
		want  string
	}{
		{
			name: "plain openai compatible",
			base: "https://api.example.com/v1", model: "m",
			want: "https://api.example.com/v1/chat/completions",
		},
		{
			name: "azure-openai resource endpoint",
			kind: "azure-openai", base: "https://res.openai.azure.com", model: "gpt-4o",
			want: "https://res.openai.azure.com/openai/deployments/gpt-4o/chat/completions?api-version=2024-12-01-preview",
		},
		{
			name: "azure-openai trims /openai",
			kind: "azure-openai", base: "https://res.openai.azure.com/openai", model: "dep",
			want: "https://res.openai.azure.com/openai/deployments/dep/chat/completions?api-version=2024-12-01-preview",
		},
		{
			name: "azure-ai classic deployment path",
			kind: "azure-ai", base: "https://res.openai.azure.com", model: "dep",
			want: "https://res.openai.azure.com/openai/deployments/dep/chat/completions?api-version=2024-12-01-preview",
		},
		{
			name: "azure-ai foundry v1",
			kind: "azure-ai", base: "https://res.services.ai.azure.com/openai/v1", model: "dep",
			want: "https://res.services.ai.azure.com/openai/v1/chat/completions",
		},
		{
			name: "azure-ai root on foundry host gets v1",
			kind: "azure-ai", base: "https://res.services.ai.azure.com", model: "dep",
			want: "https://res.services.ai.azure.com/openai/v1/chat/completions",
		},
		{
			name: "datarobot llm gateway default",
			kind: "datarobot", base: "https://app.datarobot.com", model: "m",
			want: "https://app.datarobot.com/api/v2/genai/llmgw/chat/completions/",
		},
		{
			name: "datarobot deployment",
			kind: "datarobot", base: "https://app.datarobot.com/api/v2/deployments/abc", model: "m",
			want: "https://app.datarobot.com/api/v2/deployments/abc/chat/completions",
		},
		{
			name: "watsonx default host",
			kind: "watsonx", base: "https://ca-tor.ml.cloud.ibm.com", model: "m",
			want: "https://ca-tor.ml.cloud.ibm.com/ml/gateway/v1/chat/completions",
		},
		{
			name: "watsonx already gateway base",
			kind: "watsonx", base: "https://eu-de.ml.cloud.ibm.com/ml/gateway/v1/", model: "m",
			want: "https://eu-de.ml.cloud.ibm.com/ml/gateway/v1/chat/completions",
		},
		{
			name: "oci root",
			kind: "oci", base: "https://inference.generativeai.us-chicago-1.oci.oraclecloud.com", model: "m",
			want: "https://inference.generativeai.us-chicago-1.oci.oraclecloud.com/openai/v1/chat/completions",
		},
		{
			name: "oci openai base",
			kind: "oci", base: "https://inference.generativeai.us-chicago-1.oci.oraclecloud.com/openai/v1", model: "m",
			want: "https://inference.generativeai.us-chicago-1.oci.oraclecloud.com/openai/v1/chat/completions",
		},
		{
			name: "sap deployment",
			kind: "sap", base: "https://example-aicore.cfapps.eu10.hana.ondemand.com/v2/lm/deployments/abc", model: "m",
			want: "https://example-aicore.cfapps.eu10.hana.ondemand.com/v2/lm/deployments/abc/chat/completions",
		},
		{
			name: "vertex partner configured endpoint",
			kind: "vertex", base: "https://us-central1-aiplatform.googleapis.com/v1/projects/p/locations/us-central1/endpoints/openapi", model: "m",
			want: "https://us-central1-aiplatform.googleapis.com/v1/projects/p/locations/us-central1/endpoints/openapi/chat/completions",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, _, err := ChatEndpoint(tc.kind, tc.base, tc.model)
			if err != nil {
				t.Fatalf("ChatEndpoint: %v", err)
			}
			if got != tc.want {
				t.Errorf("URL = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestChatEndpointNeedsBaseURL(t *testing.T) {
	for _, kind := range []string{"", "azure-openai", "azure-ai", "datarobot", "watsonx", "oci", "sap", "vertex"} {
		if _, _, err := ChatEndpoint(kind, "", "m"); err == nil {
			t.Errorf("kind %q with empty base should be rejected", kind)
		}
	}
}

func TestSAPEndpointSetsResourceGroup(t *testing.T) {
	_, headers, err := ChatEndpoint("sap", "https://aicore/v2/lm/deployments/dep", "m")
	if err != nil {
		t.Fatal(err)
	}
	if headers["AI-Resource-Group"] != "default" {
		t.Errorf("AI-Resource-Group = %q, want default", headers["AI-Resource-Group"])
	}
}

func TestApplyAuthHeaderShapes(t *testing.T) {
	tests := []struct {
		authHeader string
		wantHeader string
		wantValue  string
	}{
		{"bearer", "Authorization", "Bearer tok"},
		{"api-key", "api-key", "tok"},
		{"authorization-key", "Authorization", "Key tok"},
		{"x-api-key", "x-api-key", "tok"},
	}
	for _, tc := range tests {
		p := NewProviderWithOptions("p", "https://example.com/v1", []string{"tok"}, nil, tc.authHeader)
		req, _ := http.NewRequest("POST", "https://example.com/v1/chat/completions", nil)
		p.applyAuth(req, "tok")
		if got := req.Header.Get(tc.wantHeader); got != tc.wantValue {
			t.Errorf("authHeader %q: %s = %q, want %q", tc.authHeader, tc.wantHeader, got, tc.wantValue)
		}
	}
}

func TestModelsEndpointNormalizers(t *testing.T) {
	got, err := ModelsEndpoint("watsonx", "https://ca-tor.ml.cloud.ibm.com")
	if err != nil {
		t.Fatal(err)
	}
	if got != "https://ca-tor.ml.cloud.ibm.com/ml/gateway/v1/models" {
		t.Errorf("watsonx models URL = %q", got)
	}
	got, err = ModelsEndpoint("", "https://api.example.com/v1")
	if err != nil {
		t.Fatal(err)
	}
	if got != "https://api.example.com/v1/models" {
		t.Errorf("plain models URL = %q", got)
	}
}
