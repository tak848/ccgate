package config

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strings"

	"github.com/tak848/ccgate/internal/llm/bedrock"
)

// Validate checks Config invariants. Returns an error describing all violations.
func (c Config) Validate() error {
	var errs []error
	if strings.TrimSpace(c.Provider.Name) == "" {
		errs = append(errs, fmt.Errorf("provider.name must not be empty"))
	}
	if strings.TrimSpace(c.Provider.Model) == "" {
		errs = append(errs, fmt.Errorf("provider.model must not be empty"))
	}
	if c.Provider.TimeoutMS != nil && *c.Provider.TimeoutMS < 0 {
		errs = append(errs, fmt.Errorf("provider.timeout_ms must not be negative, got %d", *c.Provider.TimeoutMS))
	}
	if err := validateAuth(c.Provider.Auth); err != nil {
		errs = append(errs, err)
	}
	// type=profile delegates to anthropic-sdk-go's profile loader, so
	// the abstraction only makes sense when the provider is anthropic.
	// Catch the obvious user error (`provider.name = "openai" + auth.type
	// = "profile"`) at config load time instead of at the first hook fire.
	if c.Provider.Auth != nil && c.Provider.Auth.Type == AuthTypeProfile {
		if strings.ToLower(strings.TrimSpace(c.Provider.Name)) != "anthropic" {
			errs = append(errs, fmt.Errorf(`provider.auth.type=%q is only supported when provider.name="anthropic"`, AuthTypeProfile))
		}
	}
	// type=bedrock needs a protocol that Bedrock Runtime speaks, which
	// provider.name selects. An unknown name is left to the runner, which
	// falls through instead of failing.
	if c.Provider.Auth != nil && c.Provider.Auth.Type == AuthTypeBedrock {
		if strings.EqualFold(strings.TrimSpace(c.Provider.Name), "gemini") {
			errs = append(errs, fmt.Errorf(`provider.auth.type=%q is only supported when provider.name is "anthropic" or "openai"`, AuthTypeBedrock))
		}
		if err := validateBedrockBaseURL(strings.TrimSpace(c.Provider.BaseURL)); err != nil {
			errs = append(errs, err)
		}
	}
	if c.LogMaxSize != nil && *c.LogMaxSize < 0 {
		errs = append(errs, fmt.Errorf("log_max_size must not be negative, got %d", *c.LogMaxSize))
	}
	if c.MetricsMaxSize != nil && *c.MetricsMaxSize < 0 {
		errs = append(errs, fmt.Errorf("metrics_max_size must not be negative, got %d", *c.MetricsMaxSize))
	}
	if c.FallthroughStrategy != nil {
		switch *c.FallthroughStrategy {
		case FallthroughStrategyAsk, FallthroughStrategyAllow, FallthroughStrategyDeny:
		default:
			errs = append(errs, fmt.Errorf("fallthrough_strategy must be one of %q, %q, %q, got %q",
				FallthroughStrategyAsk, FallthroughStrategyAllow, FallthroughStrategyDeny, *c.FallthroughStrategy))
		}
	}
	return errors.Join(errs...)
}

// validateAuth enforces the discriminated-union shape of provider.auth.
//
// Rules per type:
//
//   - type=exec: command required (non-empty after trim);
//     refresh_margin_ms / timeout_ms / cache_key / shell are
//     optional. path is forbidden.
//   - type=file: path optional (runner falls back to
//     config.DefaultAuthPath for the target). When set it must be
//     absolute, `~/`-prefixed, or relative; bare `~` and `~/` are
//     rejected (they expand to the home dir itself, not a file).
//     refresh_margin_ms / timeout_ms are allowed (timeout bounds
//     the file read for stalled mounts). command / cache_key /
//     shell are forbidden.
//   - type=profile: see validateAuthProfile.
//   - type=bedrock: profile and region optional. Everything else is forbidden.
//   - type unknown / empty: rejected.
//
// region is forbidden for every type but bedrock.
//
// Auth omitted entirely (nil) means env-var fallback, which Validate
// always accepts here — the resolution path is exercised in runner.
func validateAuth(a *AuthConfig) error {
	if a == nil {
		return nil
	}
	var regionErr error
	if a.Region != "" && a.Type != AuthTypeBedrock {
		regionErr = fmt.Errorf("provider.auth.region is only allowed when type=%q", AuthTypeBedrock)
	}
	switch a.Type {
	case AuthTypeExec:
		return errors.Join(validateAuthExec(a), regionErr)
	case AuthTypeFile:
		return errors.Join(validateAuthFile(a), regionErr)
	case AuthTypeProfile:
		return errors.Join(validateAuthProfile(a), regionErr)
	case AuthTypeBedrock:
		return validateAuthBedrock(a)
	case "":
		return fmt.Errorf("provider.auth.type must be set to %q, %q, %q, or %q", AuthTypeExec, AuthTypeFile, AuthTypeProfile, AuthTypeBedrock)
	default:
		return fmt.Errorf("provider.auth.type %q is not supported (allowed: %q, %q, %q, %q)",
			a.Type, AuthTypeExec, AuthTypeFile, AuthTypeProfile, AuthTypeBedrock)
	}
}

// validateBedrockBaseURL requires https outside the local machine: the
// request carries an AWS session token, and the response decides whether
// a tool call is allowed.
func validateBedrockBaseURL(baseURL string) error {
	if baseURL == "" {
		return nil
	}
	u, err := url.Parse(baseURL)
	if err != nil {
		return fmt.Errorf("provider.base_url: %w", err)
	}
	if u.Host != "" && (u.Scheme == "https" || u.Scheme == "http" && isLoopback(u.Hostname())) {
		return nil
	}
	return fmt.Errorf("provider.base_url must start with https:// when provider.auth.type=%q, unless it is on localhost", AuthTypeBedrock)
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.IsLoopback()
}

// validateAuthBedrock rejects the fields of the other types. The AWS SDK
// owns the credential lifecycle.
func validateAuthBedrock(a *AuthConfig) error {
	var errs []error
	if a.Profile != "" && strings.TrimSpace(a.Profile) == "" {
		errs = append(errs, fmt.Errorf("provider.auth.profile must not be whitespace only"))
	}
	if a.Region != "" && !bedrock.ValidRegion(a.Region) {
		errs = append(errs, fmt.Errorf("provider.auth.region %q is not an AWS region", a.Region))
	}
	for _, f := range []struct {
		name string
		set  bool
	}{
		{"command", a.Command != ""},
		{"shell", a.Shell != ""},
		{"path", a.Path != nil},
		{"refresh_margin_ms", a.RefreshMarginMS != nil},
		{"timeout_ms", a.TimeoutMS != nil},
		{"cache_key", a.CacheKey != ""},
	} {
		if f.set {
			errs = append(errs, fmt.Errorf("provider.auth.%s is not supported when type=%q", f.name, AuthTypeBedrock))
		}
	}
	return errors.Join(errs...)
}

func validateAuthExec(a *AuthConfig) error {
	var errs []error
	if strings.TrimSpace(a.Command) == "" {
		errs = append(errs, fmt.Errorf("provider.auth.command must not be empty when type=%q", AuthTypeExec))
	}
	if a.Path != nil {
		errs = append(errs, fmt.Errorf("provider.auth.path is only allowed when type=%q", AuthTypeFile))
	}
	if a.Profile != "" {
		errs = append(errs, fmt.Errorf("provider.auth.profile is only allowed when type is %q or %q", AuthTypeProfile, AuthTypeBedrock))
	}
	switch a.Shell {
	case "", AuthShellBash, AuthShellPowerShell:
	default:
		errs = append(errs, fmt.Errorf("provider.auth.shell must be %q or %q, got %q",
			AuthShellBash, AuthShellPowerShell, a.Shell))
	}
	if a.RefreshMarginMS != nil && *a.RefreshMarginMS < 0 {
		errs = append(errs, fmt.Errorf("provider.auth.refresh_margin_ms must not be negative, got %d", *a.RefreshMarginMS))
	}
	if a.TimeoutMS != nil && *a.TimeoutMS <= 0 {
		errs = append(errs, fmt.Errorf("provider.auth.timeout_ms must be positive, got %d", *a.TimeoutMS))
	}
	// cache_key: any string accepted; the value is used as-is.
	return errors.Join(errs...)
}

func validateAuthFile(a *AuthConfig) error {
	var errs []error
	// Path is optional: nil = "omit, use the default per target".
	// An explicit empty string is rejected so a config that
	// produced "" via std.native('env') etc. surfaces as a config
	// error instead of silently sharing the default with omitted
	// configs.
	if a.Path != nil {
		if *a.Path == "" {
			errs = append(errs, fmt.Errorf("provider.auth.path must not be an empty string; omit the field to use the default"))
		} else if err := validateAuthPath(*a.Path); err != nil {
			errs = append(errs, err)
		}
	}
	if a.Command != "" {
		errs = append(errs, fmt.Errorf("provider.auth.command is only allowed when type=%q", AuthTypeExec))
	}
	if a.Shell != "" {
		errs = append(errs, fmt.Errorf("provider.auth.shell is only allowed when type=%q", AuthTypeExec))
	}
	if a.Profile != "" {
		errs = append(errs, fmt.Errorf("provider.auth.profile is only allowed when type is %q or %q", AuthTypeProfile, AuthTypeBedrock))
	}
	if a.TimeoutMS != nil && *a.TimeoutMS <= 0 {
		errs = append(errs, fmt.Errorf("provider.auth.timeout_ms must be positive, got %d", *a.TimeoutMS))
	}
	if a.CacheKey != "" {
		errs = append(errs, fmt.Errorf("provider.auth.cache_key is only allowed when type=%q", AuthTypeExec))
	}
	if a.RefreshMarginMS != nil && *a.RefreshMarginMS < 0 {
		errs = append(errs, fmt.Errorf("provider.auth.refresh_margin_ms must not be negative, got %d", *a.RefreshMarginMS))
	}
	return errors.Join(errs...)
}

// validateAuthPath rejects only the obviously broken cases (empty
// string, bare home-directory). Absolute paths, `~/`-prefixed
// paths, and relative paths are all accepted; relative paths
// resolve from the hook's working directory (the project root for
// Claude Code / Codex CLI), matching how those tools resolve
// `command` paths in their own hook configs.
func validateAuthPath(path string) error {
	v := strings.TrimSpace(path)
	if v == "~" || v == "~/" {
		return fmt.Errorf("provider.auth.path must point at a file, got bare %q", v)
	}
	return nil
}

// validateAuthProfile enforces the rules for type=profile (Anthropic
// only). The SDK's profile loader runs at hook fire time and
// surfaces real semantic failures (missing config, invalid name,
// missing credentials) as ErrProfileUnavailable -> fallthrough, so
// ccgate-side validation only catches the obvious config-shape
// mistakes:
//
//   - profile optional; whitespace-only is rejected (almost certainly
//     a templating mistake). Character-set rules are delegated to
//     anthropicconfig.LoadProfile's own validateProfileName so the
//     two implementations cannot drift.
//   - command / path / shell / refresh_margin_ms / timeout_ms /
//     cache_key are all forbidden — the profile path delegates the
//     credential lifecycle to the SDK, so none of them have anything
//     to bound or salt on the ccgate side.
func validateAuthProfile(a *AuthConfig) error {
	var errs []error
	if a.Profile != "" && strings.TrimSpace(a.Profile) == "" {
		errs = append(errs, fmt.Errorf("provider.auth.profile must not be whitespace only"))
	}
	if a.Command != "" {
		errs = append(errs, fmt.Errorf("provider.auth.command is only allowed when type=%q", AuthTypeExec))
	}
	if a.Path != nil {
		errs = append(errs, fmt.Errorf("provider.auth.path is only allowed when type=%q", AuthTypeFile))
	}
	if a.Shell != "" {
		errs = append(errs, fmt.Errorf("provider.auth.shell is only allowed when type=%q", AuthTypeExec))
	}
	if a.RefreshMarginMS != nil {
		errs = append(errs, fmt.Errorf("provider.auth.refresh_margin_ms is not supported when type=%q (SDK manages refresh internally)", AuthTypeProfile))
	}
	if a.TimeoutMS != nil {
		errs = append(errs, fmt.Errorf("provider.auth.timeout_ms is not supported when type=%q (SDK owns the credential lifecycle)", AuthTypeProfile))
	}
	if a.CacheKey != "" {
		errs = append(errs, fmt.Errorf("provider.auth.cache_key is only allowed when type=%q", AuthTypeExec))
	}
	return errors.Join(errs...)
}
