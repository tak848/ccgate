// Package anthropic implements llm.Provider against the Anthropic
// Messages API. The client is target-agnostic: callers (cmd/claude,
// cmd/codex) build their own Prompt and feed it through Decide.
package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"strings"
	"time"

	anthropicsdk "github.com/anthropics/anthropic-sdk-go/v2"
	anthropicconfig "github.com/anthropics/anthropic-sdk-go/v2/config"
	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"github.com/tak848/ccgate/internal/llm"
)

const (
	maxTokens  = 4096
	maxRetries = 5
)

// proxyAPIVersion is the anthropic-version sent to a proxy (see
// viaProxy). anthropic-sdk-go v2 sends 2026-10-21 and the API key as
// Authorization: Bearer, while v1 sent 2023-06-01 and X-Api-Key, and an
// Anthropic-compatible proxy that worked with v1 may accept only those.
// Requests to a proxy keep v1's version and key header so upgrading
// ccgate does not break them. The request ccgate builds uses none of
// the fields the two versions treat differently.
const proxyAPIVersion = "2023-06-01"

// claudeAPIBaseURL is the SDK's default base URL. A base_url set to it
// still reaches the Claude API, not a proxy.
const claudeAPIBaseURL = "https://api.anthropic.com"

// viaProxy reports whether requests sent to baseURL go somewhere other
// than the Claude API. An empty baseURL means the SDK's default.
func viaProxy(baseURL string) bool {
	return baseURL != "" && strings.TrimRight(baseURL, "/") != claudeAPIBaseURL
}

// ErrNoAPIKey is returned by Decide when neither
// CCGATE_ANTHROPIC_API_KEY nor ANTHROPIC_API_KEY is set, and no
// alternative credential source (auth.type=profile) was declared.
// Callers should treat this as a fallthrough (not a hard error) so
// the hook degrades gracefully when the user has not configured a
// credential.
var ErrNoAPIKey = errors.New("anthropic: no credential available (CCGATE_ANTHROPIC_API_KEY / ANTHROPIC_API_KEY / auth.type=profile)")

// ErrProfileUnavailable signals that a declared `auth.type=profile`
// could not produce a usable credential before the SDK's
// request-time middleware would have been called. runner.decide()
// converts this into a kind=credential_unavailable, reason=profile_load
// fallthrough so the upstream tool prompts the user instead of the
// hook crashing.
//
// Wrap range (intentionally narrow):
//
//   - LoadConfig / LoadProfile failures (config file missing / parse
//     errors / SDK validateProfileName rejecting a typo'd name).
//   - user_oauth credentials file preflight failures (file missing,
//     stat error).
//
// Excluded: SDK request-time errors (refresh-token failures, on-disk
// shape / permission errors). Those live behind the SDK's
// internal/auth package and cannot be type-asserted from outside —
// they keep the existing exit-1 path until upstream surfaces a
// stable typed error. Issue #67 (`ccgate doctor` + best-effort
// notifications) is the planned user-facing surface for those.
var ErrProfileUnavailable = errors.New("anthropic: profile credentials unavailable")

// Client is a stateless wrapper around the Anthropic SDK that
// implements llm.Provider. Either APIKey or UseProfile must be set;
// BaseURL lets tests point the client at a httptest.Server.
type Client struct {
	APIKey  string
	BaseURL string

	// Profile is the named Anthropic profile to load when UseProfile
	// is true. Empty Profile + UseProfile=true delegates resolution
	// to anthropicconfig.LoadConfig (env / active_config / "default").
	Profile string

	// ReasoningEffort is the cross-provider knob; reasoningParams
	// turns it into this API's `thinking` / `output_config.effort`
	// pair. Empty sends neither.
	ReasoningEffort string

	// UseProfile selects the profile-delegation path: ccgate calls
	// anthropicconfig.LoadProfile / LoadConfig directly and feeds
	// the resulting *Config into option.WithConfig. (Env-default
	// suppression via option.WithoutEnvironmentDefaults is applied
	// unconditionally by Decide for every mode, not just this one.)
	UseProfile bool
}

// Decide sends a single classification request and parses the
// structured response into llm.Result.
func (c *Client) Decide(ctx context.Context, p llm.Prompt) (llm.Result, error) {
	if !c.UseProfile && c.APIKey == "" {
		return llm.Result{}, ErrNoAPIKey
	}

	if p.TimeoutMS > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(p.TimeoutMS)*time.Millisecond)
		defer cancel()
	}

	endpointOpts, err := c.endpointOptions()
	if err != nil {
		return llm.Result{}, err
	}
	return decide(ctx, p, c.ReasoningEffort, false, endpointOpts...)
}

// DecideOnBedrock shares Claude's schema and reasoning settings. The caller
// supplies the AWS endpoint, credentials and deadline.
func DecideOnBedrock(ctx context.Context, p llm.Prompt, reasoningEffort string, opts ...option.RequestOption) (llm.Result, error) {
	return decide(ctx, p, reasoningEffort, true, opts...)
}

func decide(ctx context.Context, p llm.Prompt, reasoningEffort string, bedrock bool, endpointOpts ...option.RequestOption) (llm.Result, error) {
	// WithoutEnvironmentDefaults is unconditional: ccgate always resolves
	// its own credential (exec/file via keystore, profile via the SDK
	// loader, or a *_API_KEY env var it reads itself), so the SDK must
	// contribute nothing from the ambient environment. Without it,
	// anthropic.NewClient prepends DefaultClientOptions, which autoloads a
	// stray ANTHROPIC_API_KEY / ANTHROPIC_AUTH_TOKEN / ANTHROPIC_BASE_URL or
	// an on-disk fallback profile (active_config / "default"). In the
	// WithAPIKey branch a leftover default profile then gets shadowed by our
	// explicit key, which makes the SDK emit a misleading "ANTHROPIC_API_KEY
	// is set ... takes precedence over the profile" warning even though the
	// env var is empty/unset. Suppressing env defaults keeps every mode
	// deterministic: only ccgate's resolved credential and configured
	// base_url reach the request.
	opts := []option.RequestOption{
		option.WithMaxRetries(maxRetries),
		option.WithoutEnvironmentDefaults(),
	}
	client := anthropicsdk.NewClient(append(opts, endpointOpts...)...)

	// The SDK's Schema field is map[string]any, whose keys the encoder
	// sorts alphabetically; OutputSchemaMap injects `properties` as a
	// json.RawMessage so the reason-first property order survives. See
	// llm.OutputSchemaMap.
	schema, err := llm.OutputSchemaMap()
	if err != nil {
		return llm.Result{}, fmt.Errorf("generate output schema: %w", err)
	}

	thinking, effort := reasoningParams(reasoningEffort)

	// No Temperature: claude-sonnet-5 rejects the field outright
	// ("`temperature` is deprecated for this model"), so no value is
	// portable across models and omitting it is the only shape that
	// works everywhere.
	message, err := client.Messages.New(ctx, anthropicsdk.MessageNewParams{
		Model:     anthropicsdk.Model(p.Model),
		MaxTokens: maxTokens,
		System: []anthropicsdk.TextBlockParam{{
			Text:         p.System,
			CacheControl: anthropicsdk.NewCacheControlEphemeralParam(),
		}},
		Messages: []anthropicsdk.MessageParam{anthropicsdk.NewUserMessage(userBlocks(p)...)},
		OutputConfig: anthropicsdk.OutputConfigParam{
			Format: anthropicsdk.JSONOutputFormatParam{Schema: schema},
			Effort: effort,
		},
		Thinking: thinking,
	})
	if err != nil {
		// SDK request-time OAuth refresh / credential resolution
		// failures live in internal/auth and cannot be type-asserted.
		// They keep the existing exit-1 path; runner.redactProviderError
		// strips any chatty proxy body before logging.
		return llm.Result{}, fmt.Errorf("anthropic API: %w", err)
	}

	usage := &llm.Usage{
		InputTokens:       message.Usage.InputTokens + message.Usage.CacheReadInputTokens + message.Usage.CacheCreationInputTokens,
		CachedInputTokens: message.Usage.CacheReadInputTokens,
		OutputTokens:      message.Usage.OutputTokens,
	}

	// The classifier requests neither tools nor stop sequences. Only a
	// completed assistant turn can supply the structured decision.
	if bedrock && (message.Type != "message" || message.Role != "assistant" || message.StopReason != anthropicsdk.StopReasonEndTurn) {
		slog.Warn("bedrock response did not complete an assistant turn")
		return llm.Result{Usage: usage, Unusable: true}, nil
	}

	if message.StopReason == anthropicsdk.StopReasonMaxTokens || message.StopReason == anthropicsdk.StopReasonRefusal {
		slog.Warn("anthropic response truncated or refused", "stop_reason", message.StopReason)
		return llm.Result{Usage: usage, Unusable: true}, nil
	}

	text := extractMessageText(message)
	slog.Info("anthropic response", "raw", text)
	if text == "" {
		slog.Warn("anthropic response had no text content")
		return llm.Result{Usage: usage, Unusable: true}, nil
	}

	var output llm.Output
	if err := json.Unmarshal([]byte(text), &output); err != nil {
		return llm.Result{Usage: usage}, fmt.Errorf("parse LLM response: %w", err)
	}
	if output.Behavior == llm.BehaviorDeny && strings.TrimSpace(output.DenyMessage) == "" {
		output.DenyMessage = llm.DefaultDenyMessage
	}

	return llm.Result{Output: output, Usage: usage}, nil
}

// userBlocks keeps the blocks of the conversation apart, because a block is
// the smallest unit the prompt cache reuses. The system prompt and the
// conversation use up to four breakpoints, which is the API's limit.
func userBlocks(p llm.Prompt) []anthropicsdk.ContentBlockParamUnion {
	blocks := make([]anthropicsdk.ContentBlockParamUnion, 0, len(p.Conversation)+1)
	for _, b := range p.Conversation {
		block := anthropicsdk.NewTextBlock(b.Text)
		if b.CacheBreakpoint {
			block.OfText.CacheControl = anthropicsdk.NewCacheControlEphemeralParam()
		}
		blocks = append(blocks, block)
	}
	return append(blocks, anthropicsdk.NewTextBlock(p.User))
}

// reasoningParams maps the cross-provider reasoning_effort value onto
// this API's two independent knobs: `thinking` decides whether Claude
// thinks at all, and `output_config.effort` decides how much work it
// puts into the whole response (which, in adaptive mode, includes how
// often and how deeply it thinks).
//
// llm.ReasoningEffortNone becomes `thinking: {type: "disabled"}` and
// nothing else. It cannot become `effort: "low"` for two reasons:
// low is not off ("Claude minimizes thinking ... will still think on
// sufficiently difficult problems"), and `effort` is rejected outright
// by models that predate it — claude-haiku-4-5-20251001 answers
// "This model does not support the effort parameter." Sending only
// `thinking` keeps the default working on every model.
//
// Every other level pairs `thinking: {type: "adaptive"}` with the
// effort. Both are needed: on Claude 5 thinking is already on, so
// `thinking` is redundant there, but on Opus 4.8 / Sonnet 4.6 leaving
// it out means no thinking happens at all — sending both makes
// reasoning_effort: "low" mean the same thing across generations.
// Note this combination is what a model that predates adaptive
// thinking rejects ("adaptive thinking is not supported on this
// model"), which is the documented cost of asking an old model to
// reason.
func reasoningParams(effort string) (anthropicsdk.ThinkingConfigParamUnion, anthropicsdk.OutputConfigEffort) {
	switch effort {
	case llm.ReasoningEffortOff:
		return anthropicsdk.ThinkingConfigParamUnion{}, ""
	case llm.ReasoningEffortNone:
		return anthropicsdk.ThinkingConfigParamUnion{
			OfDisabled: &anthropicsdk.ThinkingConfigDisabledParam{},
		}, ""
	default:
		return anthropicsdk.ThinkingConfigParamUnion{
			OfAdaptive: &anthropicsdk.ThinkingConfigAdaptiveParam{},
		}, anthropicsdk.OutputConfigEffort(effort)
	}
}

// endpointOptions returns the credential and base URL options.
// Requests to the Claude API use the SDK's defaults. Requests to a
// proxy keep the version and API key header v1 sent (see
// proxyAPIVersion); a profile's token already went in Authorization
// under v1, so only the API key path changes header.
func (c *Client) endpointOptions() ([]option.RequestOption, error) {
	var opts []option.RequestOption
	// Requests go to provider.base_url when it is set, and otherwise to
	// the profile's base_url.
	baseURL := c.BaseURL
	switch {
	case c.UseProfile:
		profileOpts, profileBaseURL, err := c.resolveProfileOptions()
		if err != nil {
			return nil, err
		}
		opts = append(opts, profileOpts...)
		if baseURL == "" {
			baseURL = profileBaseURL
		}
	case viaProxy(c.BaseURL):
		// The SDK sends a hand-set key header as it is and adds no
		// credential of its own.
		opts = append(opts,
			option.WithHeader("X-Api-Key", c.APIKey),
			option.WithHeaderDel("Authorization"),
		)
	default:
		opts = append(opts, option.WithAPIKey(c.APIKey))
	}
	if c.BaseURL != "" {
		opts = append(opts, option.WithBaseURL(c.BaseURL))
	}
	if viaProxy(baseURL) {
		opts = append(opts, option.WithHeader("anthropic-version", proxyAPIVersion))
	}
	return opts, nil
}

// resolveProfileOptions runs the profile-mode credential pipeline
// (LoadProfile / LoadConfig + preflight) and returns the SDK options
// that wire the resolved config into NewClient, along with the
// profile's base_url (empty when it sets none). Any failure surfaces
// as ErrProfileUnavailable so runner.decide() can route the
// fallthrough.
func (c *Client) resolveProfileOptions() ([]option.RequestOption, string, error) {
	cfg, err := loadProfileConfig(c.Profile)
	if err != nil {
		// Don't %w-wrap the SDK error: its message can include the
		// resolved config path. Log the secret-free error_class via
		// slog and return a sanitized sentinel.
		slog.Warn("anthropic profile load failed",
			"kind", llm.FallthroughKindCredentialUnavailable,
			"reason", "profile_load",
			"source", "profile",
			"error_class", classifyProfileLoadError(err),
			"profile_name_set", c.Profile != "",
		)
		return nil, "", fmt.Errorf("%w: load profile", ErrProfileUnavailable)
	}

	if err := preflightCredentials(cfg); err != nil {
		return nil, "", err
	}

	slog.Info("credential source selected",
		"source", "profile",
		"profile_name_set", c.Profile != "",
	)
	// Only the profile wiring lives here; env-default suppression
	// (option.WithoutEnvironmentDefaults) is applied unconditionally by
	// Decide for every mode, so it is not repeated here.
	return []option.RequestOption{
		option.WithConfig(cfg),
	}, cfg.BaseURL, nil
}

// loadProfileConfig calls the SDK's profile loader. Empty profile
// goes through LoadConfig (env / active_config / "default"), a named
// profile bypasses the resolution chain via LoadProfile.
func loadProfileConfig(profile string) (*anthropicconfig.Config, error) {
	if profile != "" {
		return anthropicconfig.LoadProfile(anthropicconfig.DefaultDir(), profile)
	}
	return anthropicconfig.LoadConfig()
}

// preflightCredentials runs the user_oauth-only credentials-file
// existence check before letting the SDK middleware try to read it.
// oidc_federation profiles skip the check because cache misses are
// expected (the SDK does a fresh token exchange).
//
// Stat errors are split: ErrNotExist becomes credentials_missing
// (recovery: `ant auth login --profile <name>`); anything else
// (permission denied, ENOTDIR, ...) becomes credentials_stat_failed
// because re-running ant would not fix it.
func preflightCredentials(cfg *anthropicconfig.Config) error {
	if cfg.AuthenticationInfo == nil ||
		cfg.AuthenticationInfo.Type != anthropicconfig.AuthenticationTypeUserOAuth ||
		cfg.AuthenticationInfo.CredentialsPath == "" {
		return nil
	}
	if _, statErr := os.Stat(cfg.AuthenticationInfo.CredentialsPath); statErr != nil {
		if !errors.Is(statErr, fs.ErrNotExist) {
			slog.Warn("anthropic profile credentials stat failed",
				"kind", llm.FallthroughKindCredentialUnavailable,
				"reason", "profile_load",
				"source", "profile",
				"error_class", "credentials_stat_failed",
			)
			return fmt.Errorf("%w: credentials stat failed", ErrProfileUnavailable)
		}
		slog.Warn("anthropic profile credentials missing",
			"kind", llm.FallthroughKindCredentialUnavailable,
			"reason", "profile_load",
			"source", "profile",
			"error_class", "credentials_missing",
		)
		return fmt.Errorf("%w: credentials missing (preflight)", ErrProfileUnavailable)
	}
	return nil
}

// classifyProfileLoadError buckets a LoadProfile / LoadConfig error
// into one of four secret-free labels. The SDK does not export
// dedicated error sentinels for the semantic cases (auth block
// missing, name validation, etc.), so anything that isn't an
// obvious not-exist / JSON syntax error lands in
// "profile_config_invalid" as a catch-all bucket. Recovery guidance
// in docs/api-key-helper.md keys off these labels.
func classifyProfileLoadError(err error) string {
	if errors.Is(err, fs.ErrNotExist) {
		return "profile_config_missing"
	}
	if _, ok := errors.AsType[*json.SyntaxError](err); ok {
		return "profile_config_parse"
	}
	if err != nil {
		return "profile_config_invalid"
	}
	return "unknown"
}

func extractMessageText(message *anthropicsdk.Message) string {
	if message == nil {
		return ""
	}
	var text strings.Builder
	for _, block := range message.Content {
		switch variant := block.AsAny().(type) {
		case anthropicsdk.TextBlock:
			text.WriteString(variant.Text)
		}
	}
	return strings.TrimSpace(text.String())
}
