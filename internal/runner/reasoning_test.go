package runner

import (
	"testing"

	"github.com/tak848/ccgate/internal/config"
	"github.com/tak848/ccgate/internal/llm"
	"github.com/tak848/ccgate/internal/llm/anthropic"
	"github.com/tak848/ccgate/internal/llm/bedrock"
	"github.com/tak848/ccgate/internal/llm/gemini"
	"github.com/tak848/ccgate/internal/llm/openai"
)

// TestNewProviderClientCarriesReasoningEffort guards the wiring: every
// provider client has its own ReasoningEffort field, so a new provider
// added to the switch without the field set would silently fall back
// to the model's own default reasoning.
func TestNewProviderClientCarriesReasoningEffort(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		provider string
		auth     *config.AuthConfig
		effort   *string
		want     string
	}{
		"bedrock gets the default":    {provider: "anthropic", auth: &config.AuthConfig{Type: config.AuthTypeBedrock}, want: config.DefaultReasoningEffort},
		"the opt-out reaches bedrock": {provider: "openai", auth: &config.AuthConfig{Type: config.AuthTypeBedrock}, effort: new(llm.ReasoningEffortOff), want: llm.ReasoningEffortOff},
		"openai gets the default":     {provider: "openai", want: config.DefaultReasoningEffort},
		"gemini gets the default":     {provider: "gemini", want: config.DefaultReasoningEffort},
		"anthropic gets the default":  {provider: "anthropic", want: config.DefaultReasoningEffort},
		"openai gets an explicit set": {provider: "openai", effort: new(llm.ReasoningEffortLow), want: llm.ReasoningEffortLow},
		"the opt-out reaches openai":  {provider: "openai", effort: new(llm.ReasoningEffortOff), want: llm.ReasoningEffortOff},
		"the opt-out reaches gemini":  {provider: "gemini", effort: new(llm.ReasoningEffortOff), want: llm.ReasoningEffortOff},
		"the opt-out reaches claude":  {provider: "anthropic", effort: new(llm.ReasoningEffortOff), want: llm.ReasoningEffortOff},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := config.ProviderConfig{Name: tc.provider, Model: "m", Auth: tc.auth, ReasoningEffort: tc.effort}
			cli := newProviderClient(tc.provider, p, "key", "")

			var got string
			switch c := cli.(type) {
			case *openai.Client:
				got = c.ReasoningEffort
			case *gemini.Client:
				got = c.ReasoningEffort
			case *anthropic.Client:
				got = c.ReasoningEffort
			case *bedrock.Client:
				got = c.ReasoningEffort
			default:
				t.Fatalf("unexpected client type %T", cli)
			}
			if got != tc.want {
				t.Fatalf("ReasoningEffort = %q, want %q", got, tc.want)
			}
		})
	}
}
