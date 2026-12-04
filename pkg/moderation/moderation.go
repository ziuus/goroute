// Package moderation implements the /v1/moderations family. Endpoints come from
// the catalog generated from OmniRoute's moderation registry, and the provider's
// verdict is relayed exactly as returned: GoRoute never fabricates a result.
package moderation

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/ziuus/goroute/pkg/upstream"
)

// Spec is the subset of a catalog entry needed to call a moderation endpoint.
type Spec struct {
	ProviderID string
	BaseURL    string
	AuthHeader string
	Format     string
}

// Result is the provider's reply, relayed verbatim.
type Result = upstream.Response

// Do sends the moderation request to the provider and returns its response.
// Transport failures are errors; upstream HTTP errors are returned as results so
// the caller can relay the provider's own status and body.
func Do(ctx context.Context, spec Spec, credential, model string, input json.RawMessage) (*Result, error) {
	if spec.BaseURL == "" {
		return nil, fmt.Errorf("provider %s has no moderation endpoint", spec.ProviderID)
	}
	if spec.Format != "" && spec.Format != "openai" {
		return nil, fmt.Errorf("provider %s uses the %q moderation protocol, which GoRoute does not implement", spec.ProviderID, spec.Format)
	}
	if !upstream.SupportedAuthHeader(spec.AuthHeader) {
		return nil, fmt.Errorf("provider %s requires %q authentication, which GoRoute does not implement", spec.ProviderID, spec.AuthHeader)
	}
	if len(input) == 0 {
		return nil, fmt.Errorf("input is required")
	}

	payload, err := json.Marshal(map[string]any{"model": model, "input": input})
	if err != nil {
		return nil, err
	}
	return upstream.PostJSON(ctx, spec.BaseURL, spec.AuthHeader, credential, payload)
}
