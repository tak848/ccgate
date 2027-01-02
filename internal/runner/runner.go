// Package runner is the entire ccgate PermissionRequest hook
// orchestration. There is no per-target adapter layer: stdin shapes
// are shared across Claude Code, Codex CLI, and Devin (all deliver
// session_id / hook_event_name / tool_name / tool_input on stdin;
// Devin omits cwd/transcript_path and adds prompt_id/tool_use_id).
// The stdout shape is per-target: Claude Code and Codex CLI expect
// hookSpecificOutput.decision, while Devin reads a flat
// {"decision": "approve"|"block", "reason": ...} object -- the caller
// picks the encoder via WithOutputEncoder. Other per-target
// differences are handled here directly:
//
//   - Claude-only fields: permission_mode, permission_suggestions
//   - Codex-only fields: model, turn_id
//   - Devin-only fields: prompt_id, tool_use_id
//
// cmd/<target>/ packages stay tiny -- they only hand a config.LoadOptions
// (where to read the per-user config / write the per-target log+metrics)
// and call Run.
package runner

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	anthropicsdk "github.com/anthropics/anthropic-sdk-go/v2"
	openaisdk "github.com/openai/openai-go/v4"

	"github.com/tak848/ccgate/internal/config"
	"github.com/tak848/ccgate/internal/gitutil"
	"github.com/tak848/ccgate/internal/keystore"
	"github.com/tak848/ccgate/internal/llm"
	"github.com/tak848/ccgate/internal/llm/anthropic"
	"github.com/tak848/ccgate/internal/llm/bedrock"
	"github.com/tak848/ccgate/internal/llm/gemini"
	"github.com/tak848/ccgate/internal/llm/openai"
	"github.com/tak848/ccgate/internal/metrics"
	"github.com/tak848/ccgate/internal/prompt"
)

// PermissionModePlan is the Claude Code permission_mode value that
// puts ccgate into plan-mode evaluation.
const PermissionModePlan = "plan"

// credentialSourceProfile labels metrics / log entries when an
// auth.type=profile resolution failed. The label is runner-local
// because the profile path bypasses keystore entirely (so
// keystore.Source does not cover it), but it shares the
// credential_source slot with the keystore-managed values in
// metrics.Entry so the field has a uniform meaning.
const credentialSourceProfile = "profile"

// credentialSourceAWS and reasonAWSCredentials are the same kind of
// labels for auth.type=bedrock: the credentials come from the AWS SDK's
// credential chain. The source also marks a request that goes to Bedrock,
// whose errors need their own handling.
const (
	credentialSourceAWS  = "aws"
	reasonAWSCredentials = "aws_credentials"
)

// HookInput is the on-the-wire JSON Claude Code and Codex CLI both
// deliver to the PermissionRequest hook. Fields that only one of the
// two surfaces stay omitempty so the user payload sent to the LLM
// only contains what actually arrived.
type HookInput struct {
	SessionID      string `json:"session_id"`
	TranscriptPath string `json:"transcript_path"`
	Cwd            string `json:"cwd"`
	HookEventName  string `json:"hook_event_name"`
	ToolName       string `json:"tool_name"`

	ToolInput    HookToolInput   `json:"-"`
	ToolInputRaw json.RawMessage `json:"-"`

	// Claude-only
	PermissionMode        string            `json:"permission_mode,omitempty"`
	PermissionSuggestions []json.RawMessage `json:"permission_suggestions,omitempty"`

	// Codex-only
	Model  string `json:"model,omitempty"`
	TurnID string `json:"turn_id,omitempty"`

	// Devin-only (correlation ids; not forwarded to the LLM)
	PromptID  string `json:"prompt_id,omitempty"`
	ToolUseID string `json:"tool_use_id,omitempty"`

	// TranscriptSize limits how much of the transcript is read. No AI tool
	// sends it. `ccgate <target> log --input` prints it, so that judging an
	// old request again does not take later messages into account.
	TranscriptSize int64 `json:"transcript_size,omitempty"`
}

// HookToolInput is the canonical parsed view of tool_input shared by
// all targets. Fields are emitted unconditionally (no omitempty) so
// the LLM sees the full schema and can address fields by name even
// when the upstream tool left them empty -- the JSON shape itself
// documents what ccgate models. ToolInputRaw carries the verbatim
// upstream bytes alongside this view for tool shapes ccgate has not
// canonicalized yet.
type HookToolInput struct {
	Command        string              `json:"command"`
	Description    string              `json:"description"`
	FilePath       string              `json:"file_path"`
	Path           string              `json:"path"`
	Pattern        string              `json:"pattern"`
	Content        string              `json:"content"`
	ContentUpdates []HookContentUpdate `json:"content_updates"`
}

// HookContentUpdate is the per-hunk Edit / apply_patch payload.
type HookContentUpdate struct {
	OldString string `json:"old_str"`
	NewString string `json:"new_str"`
}

// UnmarshalJSON keeps the raw tool_input bytes around so the LLM sees
// every field the upstream hook delivered (including tool-specific
// shapes ccgate doesn't yet model) while also surfacing the parsed
// fields metrics relies on.
func (h *HookInput) UnmarshalJSON(data []byte) error {
	type alias HookInput
	var raw struct {
		alias
		ToolInput json.RawMessage `json:"tool_input"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*h = HookInput(raw.alias)
	h.ToolInputRaw = raw.ToolInput
	if len(raw.ToolInput) > 0 {
		// Best-effort parse: failure is fine for tool shapes ccgate
		// does not yet model. Raw bytes are forwarded to the LLM untouched.
		_ = json.Unmarshal(raw.ToolInput, &h.ToolInput)
	}
	return nil
}

// HookOutput is the JSON response shape Claude Code and Codex both
// expect. Devin takes a different shape -- see WithOutputEncoder.
type HookOutput struct {
	HookSpecificOutput hookSpecificOutput `json:"hookSpecificOutput"`
}

type hookSpecificOutput struct {
	HookEventName string             `json:"hookEventName"`
	Decision      decisionPayloadOut `json:"decision"`
}

type decisionPayloadOut struct {
	Behavior string `json:"behavior"`
	Message  string `json:"message,omitempty"`
}

func newHookOutput(eventName string, d llm.Decision) HookOutput {
	if eventName == "" {
		eventName = "PermissionRequest"
	}
	return HookOutput{
		HookSpecificOutput: hookSpecificOutput{
			HookEventName: eventName,
			Decision: decisionPayloadOut{
				Behavior: d.Behavior,
				Message:  d.Message,
			},
		},
	}
}

// Option customises the runner with target-specific extra inputs
// the LLM payload + system prompt should carry. Pass them via Run's
// variadic.
type Option func(*runtimeOptions)

type runtimeOptions struct {
	targetName            string
	cacheTarget           string
	cwdEnv                string
	encodeOutput          func(eventName string, d llm.Decision) any
	promptSection         func(cfg config.Config) string
	loadStaticPermissions func(cwd string) any
	loadConversation      func(transcriptPath string, size int64) []prompt.ConversationEntry
	hookFiles             func(projectRoot string) []string
	// protected is set by Run.
	protected protectedFiles
	// providerFactory is a test-only injection point for swapping
	// the live LLM client. Production code leaves it nil and falls
	// back to newProviderClient. Wired through runtimeOptions
	// instead of a package-level var so parallel tests can each pass
	// their own fake without racing.
	providerFactory func(providerName string, p config.ProviderConfig, apiKey, baseURL string) llm.Provider
}

// WithTargetName labels the host tool in the system prompt header
// (e.g. "Claude Code", "Codex CLI"). The default header text falls
// back to a generic phrasing if unset.
func WithTargetName(name string) Option {
	return func(o *runtimeOptions) { o.targetName = name }
}

// WithCwdEnv names an environment variable the target sets to the
// project root (Devin: DEVIN_PROJECT_DIR). Consulted only when the
// HookInput itself carries no cwd; the process working directory is
// the universal last resort for every target.
func WithCwdEnv(name string) Option {
	return func(o *runtimeOptions) { o.cwdEnv = name }
}

// WithOutputEncoder replaces the stdout response shape. The default
// encoder emits the Claude-Code-style hookSpecificOutput.decision
// object that Claude Code and Codex CLI both consume. Devin reads a
// flat {"decision": "approve"|"block", "reason": ...} object instead,
// so cmd/devin passes its own encoder.
func WithOutputEncoder(fn func(eventName string, d llm.Decision) any) Option {
	return func(o *runtimeOptions) { o.encodeOutput = fn }
}

// WithCacheTarget sets the per-target subdirectory name used for the
// keystore cache layout ("claude" / "codex" / ...). It must match the
// subdir cmd/<target>/ already uses for log_path / metrics_path so a
// user looking at one place sees them all together. An empty string
// is fed straight to keystore.Options.TargetName, which means the
// cache file lands one level up under $XDG_CACHE_HOME/ccgate/ and is
// shared across targets — fine for Run callers that never configure
// provider.auth (env-var path only), since nothing is written there.
func WithCacheTarget(name string) Option {
	return func(o *runtimeOptions) { o.cacheTarget = name }
}

// WithPromptSection injects target-specific guidance about which
// payload fields the target delivers and how the LLM should
// interpret them. Inserted between the decision rules and the
// allow/deny lists. The callback receives the loaded Config so the
// section can drop or alter paragraphs whose underlying payload
// field is suppressed (e.g. settings_permissions when
// include_settings_permissions_in_prompt is false). Targets that
// have nothing target-specific to say (Codex today) simply do not
// pass this option.
func WithPromptSection(fn func(cfg config.Config) string) Option {
	return func(o *runtimeOptions) { o.promptSection = fn }
}

// WithStaticPermissions injects a target-specific reader for the
// host tool's static allow/deny patterns (e.g. Claude Code's
// `~/.claude/settings.json` permissions). Returning nil omits the
// payload entry. Targets that have no equivalent (Codex today --
// its `~/.codex/config.toml` prefix_rules ingestion is a separate
// piece of work) simply do not pass this option.
func WithStaticPermissions(fn func(cwd string) any) Option {
	return func(o *runtimeOptions) { o.loadStaticPermissions = fn }
}

// WithConversation injects a target-specific reader for the conversation
// that led to the operation. The system prompt explains the conversation
// only when a target has one. Targets whose transcript format ccgate does
// not read (Codex, Devin) do not pass this option.
//
// size is the number of bytes to read from the start, or 0 for all.
func WithConversation(fn func(transcriptPath string, size int64) []prompt.ConversationEntry) Option {
	return func(o *runtimeOptions) { o.loadConversation = fn }
}

// WithHookFiles names the settings files that register the hook. See
// protectedFiles.
func WithHookFiles(fn func(projectRoot string) []string) Option {
	return func(o *runtimeOptions) { o.hookFiles = fn }
}

// WithProviderFactory replaces the LLM-client constructor used by
// decide(). Test-only: production callers leave it unset and the
// runner uses newProviderClient. The signature mirrors
// newProviderClient so a fake can implement llm.Provider with no
// awareness of the underlying SDK shape; the ProviderConfig
// argument lets fakes observe auth.type=profile + the profile name
// without re-parsing the merged config.
func WithProviderFactory(fn func(providerName string, p config.ProviderConfig, apiKey, baseURL string) llm.Provider) Option {
	return func(o *runtimeOptions) { o.providerFactory = fn }
}

// Run is the entry point. cmd/<target>/ packages call it with a
// per-target config.LoadOptions plus any target-specific Options
// (settings reader, transcript reader, ...). The rest of the flow
// is identical.
func Run(stdin io.Reader, stdout io.Writer, opts config.LoadOptions, runOpts ...Option) int {
	var ro runtimeOptions
	for _, fn := range runOpts {
		fn(&ro)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var input HookInput
	if err := json.NewDecoder(stdin).Decode(&input); err != nil {
		slog.Error("failed to decode stdin", "error", err)
		return 1
	}

	// Devin delivers no cwd on the wire -- it sets DEVIN_PROJECT_DIR
	// (and runs the hook from the project root) instead. An empty cwd
	// would silently disable git context and project-local config
	// loading, so fall back before either consumer sees it.
	if input.Cwd == "" {
		input.Cwd = resolveCwdFallback(ro.cwdEnv)
	}

	lr, err := config.Load(opts, input.Cwd)
	if err != nil {
		slog.Error("failed to load config", "error", err)
		return 1
	}
	cfg := lr.Config

	logger, cleanup := initLogger(cfg.ResolveLogPath(), cfg.IsLogDisabled(), cfg.GetLogMaxSize())
	defer cleanup()
	slog.SetDefault(logger)
	slog.Info("hook invoked",
		"tool", input.ToolName,
		"permission_mode", input.PermissionMode,
		"model", input.Model,
		"turn_id", input.TurnID,
		"config_source", string(lr.Source),
	)

	decision, hasDecision, entry, runErr := judge(ctx, lr, input, ro)
	elapsed := time.Duration(entry.ElapsedMS) * time.Millisecond

	if !cfg.IsMetricsDisabled() {
		entry.ID = newEntryID()
		metrics.Record(cfg.ResolveMetricsPath(), cfg.GetMetricsMaxSize(), entry)
		if decision.Behavior == llm.BehaviorDeny && ro.cacheTarget != "" {
			// The agent reads this, and can find out more on its own.
			decision.Message += fmt.Sprintf(" (details: ccgate %s log %s)", ro.cacheTarget, entry.ID)
		}
	}

	if runErr != nil {
		// The reasoning setting rides along because it is the request
		// parameter most likely to be behind a 400 and the one the
		// user is least likely to remember setting: which levels a
		// model accepts is narrow and version-specific, and the
		// default sends one. Reporting it unconditionally beats
		// guessing from the error text whether it was the cause.
		//
		// The attribute is named after the config key because that is
		// what it holds -- the resolved setting, not the wire value.
		// Only openai sends it verbatim: gemini lowers "none" to
		// "minimal" and anthropic has no such field at all, spelling
		// the same request as `thinking` plus `output_config.effort`.
		// docs/providers.md carries the mapping; naming this
		// `reasoning_effort` would claim a wire shape two of the three
		// providers never use.
		slog.Error("decide failed",
			"error", runErr,
			"tool", input.ToolName,
			"provider.reasoning_effort", cfg.Provider.GetReasoningEffort(),
			"elapsed_ms", elapsed.Milliseconds())
		return 1
	}
	if !hasDecision {
		slog.Info("no decision (fallthrough)", "kind", entry.FallthroughKind, "tool", input.ToolName, "elapsed_ms", elapsed.Milliseconds())
		return 0
	}

	slog.Info("decision made", "behavior", decision.Behavior, "message", decision.Message, "tool", input.ToolName, "elapsed_ms", elapsed.Milliseconds())
	encode := ro.encodeOutput
	if encode == nil {
		encode = func(eventName string, d llm.Decision) any { return newHookOutput(eventName, d) }
	}
	if err := json.NewEncoder(stdout).Encode(encode(input.HookEventName, decision)); err != nil {
		slog.Error("failed to encode response to stdout", "error", err)
		return 1
	}
	return 0
}

// judge decides the request and describes the outcome as a metrics entry.
func judge(ctx context.Context, lr config.LoadResult, in HookInput, ro runtimeOptions) (llm.Decision, bool, metrics.Entry, error) {
	ro.protected = newProtectedFiles(lr, in, ro.hookFiles)
	start := time.Now()
	decision, hasDecision, kind, reason, credSource, usage, err := decide(ctx, lr.Config, in, ro)
	entry := buildMetricsEntry(start, time.Since(start), in, lr.Config, decision, hasDecision, kind, reason, credSource, usage, err)
	return decision, hasDecision, entry, err
}

// newEntryID returns a short random ID. It only has to be unique among the
// entries that are kept.
func newEntryID() string {
	const entryIDBytes = 4
	id := make([]byte, entryIDBytes)
	_, _ = rand.Read(id) // never returns an error
	return hex.EncodeToString(id)
}

// resolveCwdFallback fills in a missing HookInput.Cwd: first the
// target-supplied env var (WithCwdEnv), then the process working
// directory -- host tools spawn the hook with cwd at the project
// root, so os.Getwd() is a safe universal last resort. Returns ""
// only when every source fails.
func resolveCwdFallback(envName string) string {
	if envName != "" {
		if dir := strings.TrimSpace(os.Getenv(envName)); dir != "" {
			return dir
		}
	}
	if wd, err := os.Getwd(); err == nil {
		return wd
	}
	return ""
}

// decide returns: the resolved Decision, whether the hook should
// emit an explicit allow/deny payload (false means "fall through to
// the upstream prompt"), the fallthrough kind classifier for
// metrics, the reason string, the credential source label
// ("exec"/"file"/"cache"/"lock") when kind is
// credential_unavailable, the LLM token usage if any, and the run
// error (only set for unrecoverable failures that should make the
// hook exit 1).
func decide(ctx context.Context, cfg config.Config, in HookInput, ro runtimeOptions) (llm.Decision, bool, string, string, string, *llm.Usage, error) {
	// Tools that require user interaction must never be auto-decided.
	// The list is shared across targets: PascalCase names are Claude
	// Code's, snake_case ones Devin's; a name another target never
	// emits simply never matches.
	switch in.ToolName {
	case "ExitPlanMode", "AskUserQuestion", "exit_plan_mode", "ask_user_question":
		slog.Info("user interaction tool: falling through", "tool", in.ToolName)
		return llm.Decision{}, false, llm.FallthroughKindUserInteraction, "", "", nil, nil
	}

	// Some permission modes hand the prompt back to the upstream tool
	// regardless of the LLM's opinion.
	switch in.PermissionMode {
	case PermissionModePlan:
		// fall through to LLM
	case "bypassPermissions":
		slog.Info("bypass mode: falling through", "tool", in.ToolName)
		return llm.Decision{}, false, llm.FallthroughKindBypass, "", "", nil, nil
	case "dontAsk":
		slog.Info("dontAsk mode: falling through", "tool", in.ToolName)
		return llm.Decision{}, false, llm.FallthroughKindDontAsk, "", "", nil, nil
	}

	if file, ok := ro.protected.writtenBy(in); ok {
		slog.Info("write to a protected file: falling through", "tool", in.ToolName, "file", file)
		return llm.Decision{}, false, llm.FallthroughKindProtectedFile, "may write to " + file, "", nil, nil
	}

	providerName := strings.ToLower(cfg.Provider.Name)
	// Trim whitespace so a templating mistake like `base_url: '   '`
	// is treated as missing rather than passed through to the SDK,
	// which would surface as a hard config error and exit 1 instead of
	// quietly using the provider's default endpoint.
	baseURL := strings.TrimSpace(cfg.Provider.BaseURL)

	apiKey, kind, reason, source, err := resolveAPIKey(ctx, cfg.Provider, providerName, ro.cacheTarget)
	if err != nil {
		// resolveAPIKey already logged the helper / file failure.
		// Intentionally fall through (never propagate this error to
		// run-level exit) so the upstream tool prompts the user
		// instead of the hook crashing — same UX as the existing
		// "no API key set" path. The kind/reason/source we captured
		// already carry the diagnostic into metrics + log.
		return llm.Decision{}, false, kind, reason, source, nil, nil //nolint:nilerr // intentional: credential failures never exit 1
	}
	// kind != "" means resolveAPIKey produced a fallthrough classifier
	// (no_apikey / unknown_provider / credential_unavailable). The
	// auth.type=profile and auth.type=bedrock paths return kind="" with an empty
	// apiKey because the SDK resolves credentials itself, so the
	// previous `apiKey == ""` guard would have short-circuited it.
	if kind != "" {
		return llm.Decision{}, false, kind, reason, source, nil, nil
	}

	p, err := buildPrompt(cfg, in, ro)
	if err != nil {
		return llm.Decision{}, false, "", "", "", nil, fmt.Errorf("build prompt: %w", err)
	}

	slog.Info("llm request",
		"provider", cfg.Provider.Name,
		"model", p.Model,
		"timeout_ms", p.TimeoutMS,
		"system_prompt", p.System,
		"conversation_bytes", len(p.UserMessage())-len(p.User),
		"user_message", redactedUserMessage(p.User),
	)

	clientFactory := ro.providerFactory
	if clientFactory == nil {
		clientFactory = newProviderClient
	}
	client := clientFactory(providerName, cfg.Provider, apiKey, baseURL)
	res, err := client.Decide(ctx, p)
	if err != nil {
		if errors.Is(err, bedrock.ErrCredentialsUnavailable) {
			// bedrock.Client already logged the secret-free error_class.
			slog.Warn("AWS credentials unavailable, falling through",
				"kind", llm.FallthroughKindCredentialUnavailable,
				"reason", reasonAWSCredentials, "source", credentialSourceAWS)
			return llm.Decision{}, false, llm.FallthroughKindCredentialUnavailable, reasonAWSCredentials, credentialSourceAWS, res.Usage, nil
		}
		// auth.type=profile preflight / load / auto-login failures
		// surface as a typed sentinel from anthropic.Client. Catch
		// them BEFORE the 401/403 router so the failure routes into
		// reason=profile_load (not provider_auth) and we don't try
		// to invalidate a keystore cache that profile mode never
		// populated. anthropic.Client already logged the
		// secret-free error_class; here we just emit the runner's
		// uniform "falling through" trace.
		if errors.Is(err, anthropic.ErrProfileUnavailable) {
			slog.Warn("profile credential unavailable, falling through",
				"kind", llm.FallthroughKindCredentialUnavailable,
				"reason", string(keystore.ReasonProfileLoad),
				"source", credentialSourceProfile,
			)
			return llm.Decision{}, false,
				llm.FallthroughKindCredentialUnavailable,
				string(keystore.ReasonProfileLoad),
				credentialSourceProfile,
				res.Usage, nil
		}
		// 401 / 403 against a key that came from a helper / file
		// path is the canonical "the credential we just used is
		// stale or wrong" signal: invalidate the keystore cache
		// (auth.type=exec only — file mode does not cache) and
		// fall through (no exit 1) so the upstream tool's prompt
		// still reaches the user.
		//
		// env-var keys are deliberately NOT routed here. ccgate
		// cannot rotate env vars, so silently turning a
		// revoked / wrong env-var key into a fallthrough would
		// hide a real user-side configuration error. Surface it
		// as a normal API error and let the existing exit-1 path
		// run.
		//
		// With auth.type=bedrock, a 403 can also mean that the role has
		// no permission on the model.
		if status, ok := providerAuthStatus(err); ok && cfg.Provider.Auth != nil {
			if cfg.Provider.Auth.Type == config.AuthTypeExec {
				invalidateAuthCache(cfg.Provider, ro.cacheTarget, providerName, baseURL)
			}
			// Deliberately do NOT log the raw err string. Both
			// anthropic-sdk-go and openai-go embed the response
			// body inside Error.Error(); a custom proxy or broker
			// might echo a credential / token / request signature
			// in its 401/403 body. Log only the secret-free
			// triage fields.
			attrs := []any{
				"kind", llm.FallthroughKindCredentialUnavailable,
				"reason", string(keystore.ReasonProviderAuth),
				"source", source,
				"status", status,
				"provider", cfg.Provider.Name,
			}
			if source == credentialSourceAWS {
				if apiErr, ok := errors.AsType[*providerError](redactBedrockError(err)); ok {
					attrs = append(attrs, "error_type", apiErr.Type, "request_id", apiErr.RequestID)
					if isBedrockAccessDenied(apiErr) {
						attrs = append(attrs, "error", apiErr.Message)
					}
				}
			}
			slog.Warn("provider rejected credential, falling through", attrs...)
			return llm.Decision{}, false, llm.FallthroughKindCredentialUnavailable, string(keystore.ReasonProviderAuth), source, res.Usage, nil
		}
		// Non-auth API errors (rate limit / 5xx / network) and
		// env-var-path 401/403 keep the existing exit-1 path.
		// Strip the raw response body so a chatty proxy cannot
		// leak credentials into ccgate.log.
		if source == credentialSourceAWS {
			return llm.Decision{}, false, "", "", "", res.Usage, redactBedrockError(err)
		}
		return llm.Decision{}, false, "", "", "", res.Usage, redactProviderError(cfg.Provider.Name, err)
	}
	if res.Unusable {
		return llm.Decision{}, false, llm.FallthroughKindAPIUnusable, "", "", res.Usage, nil
	}

	switch res.Output.Behavior {
	case llm.BehaviorAllow:
		if !saidByUser(res.Output.UserRequest, p.UserWords) {
			slog.Warn("allowed at a request the user did not make, falling through")
			return llm.Decision{}, false, llm.FallthroughKindUnverifiedRequest, res.Output.Reason, "", res.Usage, nil
		}
		return llm.Decision{Behavior: llm.BehaviorAllow, UserRequest: res.Output.UserRequest}, true, "", res.Output.Reason, "", res.Usage, nil
	case llm.BehaviorDeny:
		msg := strings.TrimSpace(res.Output.DenyMessage)
		if msg == "" {
			msg = llm.DefaultDenyMessage
		}
		return llm.Decision{Behavior: llm.BehaviorDeny, Message: msg}, true, "", res.Output.Reason, "", res.Usage, nil
	case llm.BehaviorFallthrough, "":
		if d, ok := llm.ApplyStrategy(cfg.GetFallthroughStrategy(), res.Output.Reason); ok {
			return d, true, llm.FallthroughKindLLM, res.Output.Reason, "", res.Usage, nil
		}
		return llm.Decision{}, false, llm.FallthroughKindLLM, res.Output.Reason, "", res.Usage, nil
	default:
		slog.Warn("unexpected LLM behavior", "behavior", res.Output.Behavior)
		if d, ok := llm.ApplyStrategy(cfg.GetFallthroughStrategy(), res.Output.Reason); ok {
			return d, true, llm.FallthroughKindLLM, res.Output.Reason, "", res.Usage, nil
		}
		return llm.Decision{}, false, llm.FallthroughKindLLM, res.Output.Reason, "", res.Usage, nil
	}
}

// redactProviderError keeps the diagnosable parts of an SDK error
// (status, the API's structured error `type` and `message`, request
// id) while dropping the raw response body. Both anthropic-sdk-go and
// openai-go build Error.Error() by embedding the entire response body,
// which a misbehaving proxy / gateway can populate with Authorization
// headers, request signatures, or an echo of the submitted credential.
// ccgate.log is `0644` and the metrics JSONL is consumed by the user's
// other tooling, so we can't risk that surface carrying secrets.
//
// We surface ONLY the standard `{"error":{"type","message"}}` envelope
// fields, never the raw dump: that envelope is the API's own
// human-readable description (e.g. "model: claude-haiku-4-5") and is
// exactly what a user needs to tell a model-name typo from an auth or
// rate-limit failure. A body that doesn't fit the envelope leaves
// type/message empty and collapses to "<provider> API error
// (status N)".
//
// Non-SDK errors (transport / context / parse) keep their original
// shape because we built those messages ourselves and they don't echo
// provider response bodies.
//
// The result is a *providerError, so what survives redaction stays
// inspectable via errors.As rather than only as a formatted string.
func redactProviderError(providerName string, err error) error {
	if err == nil {
		return nil
	}
	if anth, ok := errors.AsType[*anthropicsdk.Error](err); ok {
		return providerAPIError(providerName, anth.StatusCode, string(anth.Type()), errorEnvelopeMessage(anth.RawJSON()), anth.RequestID)
	}
	if oai, ok := errors.AsType[*openaisdk.Error](err); ok {
		return providerAPIError(providerName, oai.StatusCode, oai.Type, oai.Message, "")
	}
	return err
}

// providerError is the redacted form of a provider API failure: the
// diagnosable fields, without the raw response body.
//
// It is a struct rather than a formatted string because redaction is
// about dropping the body, not about erasing what the API said.
// Callers past redactProviderError can still errors.As their way to
// the status instead of parsing Error() back apart -- which is what
// keeps providerAuthStatus working no matter which side of the
// redaction it runs on.
type providerError struct {
	Provider  string
	Status    int
	Type      string
	Message   string
	RequestID string
}

// Error renders the secret-free string that reaches ccgate.log. type /
// message / requestID are appended only when present, so a body that
// did not fit the API's error envelope still yields a clean
// "<provider> API error (status N)".
func (e *providerError) Error() string {
	out := fmt.Sprintf("%s API error (status %d)", e.Provider, e.Status)
	if e.Type != "" {
		out += fmt.Sprintf(", type=%s", e.Type)
	}
	if e.Message != "" {
		out += ": " + e.Message
	}
	if e.RequestID != "" {
		out += fmt.Sprintf(" (request-id %s)", e.RequestID)
	}
	return out
}

func providerAPIError(providerName string, status int, errType, message, requestID string) error {
	return &providerError{
		Provider:  providerName,
		Status:    status,
		Type:      errType,
		Message:   message,
		RequestID: requestID,
	}
}

// errorEnvelopeMessage pulls the `error.message` field out of the
// standard provider error envelope without exposing any other part of
// the raw body. Returns "" when the body is empty or not shaped like
// {"error":{"message":"..."}}.
func errorEnvelopeMessage(rawJSON string) string {
	if rawJSON == "" {
		return ""
	}
	var envelope struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(rawJSON), &envelope); err != nil {
		return ""
	}
	return envelope.Error.Message
}

// sdkErrorResponse returns the HTTP response behind an SDK's API error,
// or nil. Both SDKs put the body back after reading it.
func sdkErrorResponse(err error) *http.Response {
	if anth, ok := errors.AsType[*anthropicsdk.Error](err); ok {
		return anth.Response
	}
	if oai, ok := errors.AsType[*openaisdk.Error](err); ok {
		return oai.Response
	}
	return nil
}

// awsErrorType returns the exception name of a Bedrock error, which AWS
// sends in a header, optionally followed by a colon and a URL.
func awsErrorType(resp *http.Response) string {
	if resp == nil {
		return ""
	}
	name, _, _ := strings.Cut(resp.Header.Get("X-Amzn-Errortype"), ":")
	return name
}

// isBedrockAccessDenied reports whether Bedrock verified the signature
// and then refused access to the model. Only then may the message of a
// 401 or 403 be logged: it tells a missing IAM permission from a model
// that the account cannot use. In signature errors, AWS echoes the
// signed headers, including the session token.
func isBedrockAccessDenied(e *providerError) bool {
	return e.Status == http.StatusForbidden &&
		(e.Type == "AccessDeniedException" || e.Type == "permission_denied_error")
}

// redactBedrockError is redactProviderError for auth.type=bedrock.
// InvokeModel sends the error type in a header and {"message":"..."} as
// the body, which the Anthropic SDK does not parse. Chat Completions
// sends {"error":{"type":"...","message":"..."}} without the header.
func redactBedrockError(err error) error {
	resp := sdkErrorResponse(err)
	if resp == nil {
		return redactProviderError("bedrock", err)
	}
	requestID := resp.Header.Get("X-Amzn-Requestid")
	if resp.Body == nil {
		return providerAPIError("bedrock", resp.StatusCode, awsErrorType(resp), "", requestID)
	}
	var body struct {
		Message string `json:"message"`
		Error   struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if decodeErr := json.NewDecoder(resp.Body).Decode(&body); decodeErr != nil {
		slog.Warn("cannot parse the Bedrock error body", "error", decodeErr)
	}
	return providerAPIError("bedrock", resp.StatusCode,
		cmp.Or(awsErrorType(resp), body.Error.Type), cmp.Or(body.Message, body.Error.Message), requestID)
}

// providerAuthStatus type-checks the error against the
// anthropic-sdk-go and openai-go SDK error envelopes (gemini
// delegates to openai internally) and reports whether it is a
// credential-rejection response (HTTP 401 or 403). Other 4xx/5xx
// responses keep the existing exit-1 behaviour because they signal
// user-recoverable issues we cannot auto-resolve from the keystore.
//
// The status code is returned alongside the boolean so callers can
// log it without dragging the raw error message (which the SDKs
// build by concatenating the response body — proxies and brokers
// sometimes echo credentials there) into ccgate.log.
//
// We deliberately do not parse the SDK error's body for a code-name
// classifier (e.g. AWS `ExpiredTokenException`). ccgate's supported
// provider paths include Bedrock, which can report 403. A
// blanket "401 or 403 ⇒ credential rejected" is the same rule that
// shipped before the auth.* refactor and matches the conservative
// "rotate sooner rather than later" failure mode.
func providerAuthStatus(err error) (int, bool) {
	if err == nil {
		return 0, false
	}
	// Redacted first: an already-redacted error still carries the
	// status, so this answers the same whichever side of
	// redactProviderError the caller sits on.
	if pe, ok := errors.AsType[*providerError](err); ok {
		return pe.Status, pe.Status == http.StatusUnauthorized || pe.Status == http.StatusForbidden
	}
	if anth, ok := errors.AsType[*anthropicsdk.Error](err); ok {
		if anth.StatusCode == http.StatusUnauthorized || anth.StatusCode == http.StatusForbidden {
			return anth.StatusCode, true
		}
		return anth.StatusCode, false
	}
	if oai, ok := errors.AsType[*openaisdk.Error](err); ok {
		if oai.StatusCode == http.StatusUnauthorized || oai.StatusCode == http.StatusForbidden {
			return oai.StatusCode, true
		}
		return oai.StatusCode, false
	}
	return 0, false
}

// invalidateAuthCache asks keystore to forget the cached credential
// so the next hook fire forces a fresh helper exec. Only callable
// when auth.type=exec actually produced a cache file; the file
// branch and the env-var path never wrote one.
//
// We rebuild the same Options keystore.Resolve was given on the
// preceding fire so CacheFingerprint hashes to the same path.
func invalidateAuthCache(p config.ProviderConfig, target, providerName, baseURL string) {
	if p.Auth == nil || p.Auth.Type != config.AuthTypeExec {
		return
	}
	shell := p.Auth.Shell
	if shell == "" {
		shell = config.AuthShellBash
	}
	opts := keystore.Options{
		Shell:        shell,
		Command:      p.Auth.Command,
		ProviderName: providerName,
		BaseURL:      baseURL,
		TargetName:   target,
		CacheKey:     p.Auth.CacheKey,
	}
	if err := keystore.Invalidate(opts); err != nil {
		// Use a unique log-only attribute so triage can tell this
		// apart from "the cache write step on a fresh helper run
		// failed" (cache_write). The hook still falls through
		// successfully — the next fire just won't get the benefit
		// of having the bad credential pre-removed.
		slog.Warn("keystore: cache invalidate failed",
			"event", "cache_invalidate_failed",
			"source", string(keystore.SourceCache),
			"error", err,
		)
	}
}

// PromptInput is the user-message JSON the LLM sees. It is the
// shared payload shape across targets: fields that one of the two
// targets does not deliver carry omitempty so they disappear from
// the JSON instead of showing up as empty values. The prompt's
// TargetSection (set via WithPromptSection) tells the LLM which
// fields are / are not present.
type PromptInput struct {
	ToolName              string            `json:"tool_name"`
	ToolInput             HookToolInput     `json:"tool_input"`
	ToolInputRaw          json.RawMessage   `json:"tool_input_raw,omitempty"`
	PermissionMode        string            `json:"permission_mode,omitempty"`
	PermissionSuggestions []json.RawMessage `json:"permission_suggestions,omitempty"`
	Context               Context           `json:"context"`
	SettingsPermissions   any               `json:"settings_permissions,omitempty"`
	Model                 string            `json:"model,omitempty"`
	TurnID                string            `json:"turn_id,omitempty"`
}

// Context bundles the working-directory + git information ccgate
// surfaces to the LLM together with the tool-derived
// referenced_paths. Wraps gitutil.Context with the path-extraction
// output so both live in one nested object the LLM can navigate by
// name.
type Context struct {
	gitutil.Context
	ReferencedPaths []string `json:"referenced_paths,omitempty"`
}

func buildPrompt(cfg config.Config, in HookInput, ro runtimeOptions) (llm.Prompt, error) {
	includeRecentTranscript := ro.loadConversation != nil && cfg.ShouldIncludeRecentTranscriptInPrompt()

	pi := PromptInput{
		ToolName:              in.ToolName,
		ToolInput:             in.ToolInput,
		ToolInputRaw:          in.ToolInputRaw,
		PermissionMode:        in.PermissionMode,
		PermissionSuggestions: in.PermissionSuggestions,
		Model:                 in.Model,
		TurnID:                in.TurnID,
		Context: Context{
			Context:         gitutil.BuildContext(in.Cwd),
			ReferencedPaths: referencedPaths(in),
		},
	}
	if ro.loadStaticPermissions != nil && cfg.ShouldIncludeSettingsPermissionsInPrompt() {
		pi.SettingsPermissions = ro.loadStaticPermissions(in.Cwd)
	}
	var conversation []prompt.ConversationEntry
	if includeRecentTranscript && in.TranscriptPath != "" {
		conversation = ro.loadConversation(in.TranscriptPath, in.TranscriptSize)
	}
	user, err := json.MarshalIndent(pi, "", "  ")
	if err != nil {
		return llm.Prompt{}, fmt.Errorf("marshal prompt input: %w", err)
	}
	var targetSection string
	if ro.promptSection != nil {
		targetSection = ro.promptSection(cfg)
	}
	p, err := prompt.Build(prompt.Args{
		TargetName:          ro.targetName,
		PlanMode:            in.PermissionMode == PermissionModePlan,
		HasRecentTranscript: includeRecentTranscript,
		Conversation:        conversation,
		TargetSection:       targetSection,
		Allow:               cfg.Allow,
		Deny:                cfg.Deny,
		Environment:         cfg.Environment,
		UserPayload:         string(user),
	})
	if err != nil {
		return llm.Prompt{}, fmt.Errorf("build prompt: %w", err)
	}
	p.Model = cfg.Provider.Model
	p.TimeoutMS = cfg.GetTimeoutMS()
	return p, nil
}

// saidByUser reports whether the quote is part of something the user said.
// Only letters and digits count, because the LLM does not always copy
// spaces, quotation marks, and other punctuation. An empty quote claims
// nothing.
func saidByUser(quote string, words []string) bool {
	if strings.TrimSpace(quote) == "" {
		return true
	}
	lettersOf := func(s string) string {
		return strings.Map(func(r rune) rune {
			if unicode.IsLetter(r) || unicode.IsNumber(r) {
				return r
			}
			return -1
		}, s)
	}
	quote = lettersOf(quote)
	return quote != "" && slices.ContainsFunc(words, func(s string) bool { return strings.Contains(lettersOf(s), quote) })
}

func redactedUserMessage(user string) string {
	payload, ok := prompt.UnwrapPayload(user)
	if !ok {
		return "{}"
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(payload), &m); err != nil {
		return "{}"
	}
	// tool_input_raw carries the verbatim upstream payload alongside
	// the parsed view -- redact both so file bodies (Edit/Write
	// content_updates) and Bash arguments (tokens, secrets) never
	// reach ccgate.log even when the parsed view alone would have.
	for _, k := range []string{"tool_input", "tool_input_raw", "permission_suggestions"} {
		if _, ok := m[k]; ok {
			m[k] = "[REDACTED]"
		}
	}
	out, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return "{}"
	}
	return string(out)
}

// resolveAPIKey decides where the provider API key comes from on
// this hook fire and returns the credential plus the metrics-friendly
// classifiers we need to log and aggregate failures.
//
// The order is fixed:
//
//  1. provider.auth (auth.type=exec / auth.type=file) via
//     internal/keystore. Configured-but-failing helpers fall through
//     with credential_unavailable rather than silently dropping back
//     to env vars (silent fallback would mask helper bugs).
//  2. CCGATE_<PROVIDER>_API_KEY then <PROVIDER>_API_KEY for the
//     known providers; anything else returns unknown_provider.
//  3. Nothing set: no_apikey for the known providers.
//
// Unknown providers short-circuit BEFORE the auth branch runs.
// Otherwise a typo like provider.name = "opena1" with an
// auth.command that returns an OpenAI-shaped key would still be
// handed to newProviderClient, which falls back to the Anthropic
// SDK by default — i.e. ccgate would send the wrong provider's
// credential to Anthropic. We refuse to resolve anything when the
// provider name is unrecognised.
//
// Returns (key, fallthroughKind, reason, source, err). On success
// `fallthroughKind` is empty and `key` is non-empty, except for
// auth.type=profile and auth.type=bedrock, where an SDK owns the credential. On
// fallthrough-class outcomes `key` is empty and the caller emits
// the upstream prompt without exiting 1. `err` is only set when
// keystore.Resolve produced one (used for log enrichment, not for
// hook exit).
func resolveAPIKey(ctx context.Context, p config.ProviderConfig, providerName, target string) (string, string, string, string, error) {
	if !isKnownProvider(providerName) {
		slog.Info("unknown provider, falling through", "provider", providerName)
		return "", llm.FallthroughKindUnknownProvider, "", "", nil
	}

	if p.Auth != nil {
		// auth.type=profile and auth.type=bedrock delegate credential
		// resolution to an SDK at request time, so runner returns
		// (key="", kind="") and lets newProviderClient build a client
		// that does it.
		switch p.Auth.Type {
		case config.AuthTypeProfile:
			return "", "", "", credentialSourceProfile, nil
		case config.AuthTypeBedrock:
			return "", "", "", credentialSourceAWS, nil
		}
		opts := keystore.Options{
			ProviderName:   providerName,
			BaseURL:        strings.TrimSpace(p.BaseURL),
			TargetName:     target,
			RefreshMargin:  p.Auth.GetRefreshMargin(),
			CommandTimeout: p.Auth.GetTimeout(),
		}
		switch p.Auth.Type {
		case config.AuthTypeExec:
			opts.Command = p.Auth.Command
			opts.CacheKey = p.Auth.CacheKey
			opts.Shell = p.Auth.Shell
			if opts.Shell == "" {
				opts.Shell = config.AuthShellBash
			}
		case config.AuthTypeFile:
			if p.Auth.Path != nil {
				opts.Path = *p.Auth.Path
			} else {
				opts.Path = config.DefaultAuthPath(target)
			}
		}
		res, err := keystore.Resolve(ctx, opts)
		if err != nil {
			slog.Warn("keystore: api key resolution failed",
				"kind", llm.FallthroughKindCredentialUnavailable,
				"reason", string(res.Reason),
				"source", string(res.Source),
				"error", err,
			)
			return "", llm.FallthroughKindCredentialUnavailable, string(res.Reason), string(res.Source), err
		}
		return res.Key, "", "", string(res.Source), nil
	}

	var primary, fallback string
	switch providerName {
	case "openai":
		primary, fallback = "CCGATE_OPENAI_API_KEY", "OPENAI_API_KEY"
	case "gemini":
		primary, fallback = "CCGATE_GEMINI_API_KEY", "GEMINI_API_KEY"
	default: // anthropic
		primary, fallback = "CCGATE_ANTHROPIC_API_KEY", "ANTHROPIC_API_KEY"
	}
	if key := strings.TrimSpace(os.Getenv(primary)); key != "" {
		return key, "", "", "", nil
	}
	if key := strings.TrimSpace(os.Getenv(fallback)); key != "" {
		return key, "", "", "", nil
	}
	slog.Warn("no API key found", "provider", providerName)
	return "", llm.FallthroughKindNoAPIKey, "", "", nil
}

// isKnownProvider gates every other code path on this file. Keep
// this list in sync with newProviderClient's switch — the two
// together define the universe of providers ccgate will route a
// real key to.
func isKnownProvider(name string) bool {
	switch name {
	case "anthropic", "openai", "gemini":
		return true
	}
	return false
}

func newProviderClient(providerName string, p config.ProviderConfig, apiKey, baseURL string) llm.Provider {
	effort := p.GetReasoningEffort()
	if p.Auth != nil && p.Auth.Type == config.AuthTypeBedrock {
		return &bedrock.Client{
			Provider:        providerName,
			Profile:         p.Auth.Profile,
			Region:          p.Auth.Region,
			BaseURL:         baseURL,
			ReasoningEffort: effort,
		}
	}
	switch providerName {
	case "openai":
		return &openai.Client{APIKey: apiKey, BaseURL: baseURL, ReasoningEffort: effort}
	case "gemini":
		return &gemini.Client{APIKey: apiKey, BaseURL: baseURL, ReasoningEffort: effort}
	default: // anthropic
		cli := &anthropic.Client{APIKey: apiKey, BaseURL: baseURL, ReasoningEffort: effort}
		// auth.type=profile delegates resolution to the SDK; apiKey
		// arrives empty in that branch and the Profile field drives
		// Decide's credential pipeline instead.
		if p.Auth != nil && p.Auth.Type == config.AuthTypeProfile {
			cli.UseProfile = true
			cli.Profile = p.Auth.Profile
		}
		return cli
	}
}

const maxTruncateLen = 200

func buildMetricsEntry(
	start time.Time,
	elapsed time.Duration,
	in HookInput,
	cfg config.Config,
	decision llm.Decision,
	hasDecision bool,
	kind string,
	llmReason string,
	credSource string,
	usage *llm.Usage,
	err error,
) metrics.Entry {
	entry := metrics.Entry{
		Timestamp:      start,
		SessionID:      in.SessionID,
		ToolName:       in.ToolName,
		PermissionMode: in.PermissionMode,
		Model:          cfg.Provider.Model,
		ElapsedMS:      elapsed.Milliseconds(),
		Cwd:            in.Cwd,
		TranscriptPath: in.TranscriptPath,
		TranscriptSize: cmp.Or(in.TranscriptSize, fileSize(in.TranscriptPath)),
		UserRequest:    truncateStr(decision.UserRequest, maxTruncateLen),
	}

	switch {
	case err != nil:
		entry.Decision = "error"
		entry.Error = truncateStr(err.Error(), maxTruncateLen)
	case hasDecision:
		entry.Decision = decision.Behavior
		if decision.Behavior == llm.BehaviorDeny {
			entry.DenyMessage = decision.Message
		}
		entry.Reason = truncateStr(llmReason, maxTruncateLen)
		if kind == llm.FallthroughKindLLM {
			entry.FallthroughKind = kind
			entry.Forced = true
		}
	default:
		entry.Decision = "fallthrough"
		entry.FallthroughKind = kind
		entry.Reason = truncateStr(llmReason, maxTruncateLen)
		if kind == llm.FallthroughKindCredentialUnavailable {
			entry.CredentialSource = credSource
		}
	}

	if usage != nil {
		entry.InputTokens = usage.InputTokens
		entry.CachedInputTokens = usage.CachedInputTokens
		entry.OutputTokens = usage.OutputTokens
	}

	if hash, err := metrics.HashToolInput(in.ToolInputRaw); err != nil {
		slog.Warn("tool input not hashed", "error", err)
	} else {
		entry.ToolInputHash = hash
	}
	entry.ToolInput = metrics.CapToolInput(metrics.ToolInputFields{
		Command:  in.ToolInput.Command,
		FilePath: in.ToolInput.FilePath,
		Path:     in.ToolInput.Path,
		Pattern:  in.ToolInput.Pattern,
	})
	return entry
}

// fileSize returns 0 when there is no such file.
func fileSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

func truncateStr(s string, maxLen int) string {
	runes := []rune(s)
	if len(runes) <= maxLen {
		return s
	}
	return string(runes[:maxLen]) + "..."
}

func initLogger(logPath string, disabled bool, maxLogSize int64) (*slog.Logger, func()) {
	if disabled {
		return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError + 1})), func() {}
	}
	logDir := filepath.Dir(logPath)
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		slog.Warn("failed to create log directory", "error", err)
		return slog.New(slog.NewTextHandler(os.Stderr, nil)), func() {}
	}
	metrics.RotateIfNeeded(logPath, maxLogSize)
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: failed to open log file %s: %v\n", logPath, err)
		return slog.New(slog.NewTextHandler(os.Stderr, nil)), func() {}
	}
	w := &atomicWriter{f: f}
	return slog.New(slog.NewTextHandler(w, nil)), func() { _ = f.Close() }
}

type atomicWriter struct {
	f  *os.File
	mu sync.Mutex
}

func (w *atomicWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.f.Write(p)
}
