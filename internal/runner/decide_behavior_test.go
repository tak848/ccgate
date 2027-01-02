package runner

import (
	"context"
	"testing"

	"github.com/tak848/ccgate/internal/config"
	"github.com/tak848/ccgate/internal/llm"
)

// stubProvider returns the same behavior for every request.
type stubProvider struct {
	behavior string
}

func (s stubProvider) Decide(context.Context, llm.Prompt) (llm.Result, error) {
	return llm.Result{Output: llm.Output{Behavior: s.behavior, Reason: "stub"}}, nil
}

func TestDecideAppliesStrategyOnlyToFallthrough(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		behavior     string
		strategy     string
		wantBehavior string // empty means no decision: the AI tool asks
		wantKind     string
	}{
		"fallthrough with strategy allow": {
			behavior: llm.BehaviorFallthrough, strategy: llm.FallthroughStrategyAllow,
			wantBehavior: llm.BehaviorAllow, wantKind: llm.FallthroughKindLLM,
		},
		"fallthrough with strategy deny": {
			behavior: llm.BehaviorFallthrough, strategy: llm.FallthroughStrategyDeny,
			wantBehavior: llm.BehaviorDeny, wantKind: llm.FallthroughKindLLM,
		},
		"fallthrough with strategy ask": {
			behavior: llm.BehaviorFallthrough, strategy: llm.FallthroughStrategyAsk,
			wantKind: llm.FallthroughKindLLM,
		},
		"empty behavior is not auto-allowed": {
			behavior: "", strategy: llm.FallthroughStrategyAllow,
			wantKind: llm.FallthroughKindAPIUnusable,
		},
		"unknown behavior is not auto-allowed": {
			behavior: "approve", strategy: llm.FallthroughStrategyAllow,
			wantKind: llm.FallthroughKindAPIUnusable,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := config.Config{
				// The profile auth type needs no key from the environment.
				Provider: config.ProviderConfig{
					Name:  "anthropic",
					Model: "test",
					Auth:  &config.AuthConfig{Type: config.AuthTypeProfile},
				},
				FallthroughStrategy: &tt.strategy,
			}
			ro := runtimeOptions{providerFactory: func(string, config.ProviderConfig, string, string) llm.Provider {
				return stubProvider{behavior: tt.behavior}
			}}
			got, decided, kind, _, _, _, err := decide(t.Context(), cfg, HookInput{ToolName: "Bash"}, ro)
			if err != nil {
				t.Fatal(err)
			}
			if got.Behavior != tt.wantBehavior || decided != (tt.wantBehavior != "") || kind != tt.wantKind {
				t.Errorf("decide() = (%q, decided=%v, kind=%q), want (%q, decided=%v, kind=%q)",
					got.Behavior, decided, kind, tt.wantBehavior, tt.wantBehavior != "", tt.wantKind)
			}
		})
	}
}
