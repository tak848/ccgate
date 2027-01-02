// Package bedrock sends ccgate's classification request to Amazon Bedrock
// under an AWS identity (provider.auth.type=bedrock).
package bedrock

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"time"

	anthropicbedrock "github.com/anthropics/anthropic-sdk-go/v2/bedrock"
	anthropicoption "github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/processcreds"
	"github.com/aws/aws-sdk-go-v2/credentials/ssocreds"
	"github.com/aws/smithy-go"
	openaibedrock "github.com/openai/openai-go/v4/bedrock"
	openaioption "github.com/openai/openai-go/v4/option"

	"github.com/tak848/ccgate/internal/llm"
	"github.com/tak848/ccgate/internal/llm/anthropic"
	"github.com/tak848/ccgate/internal/llm/openai"
)

// ErrCredentialsUnavailable returns control to the tool's permission prompt.
var ErrCredentialsUnavailable = errors.New("bedrock: AWS credentials unavailable")

var regionPattern = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]+$`)

// ValidRegion checks the region before it becomes part of the endpoint URL.
func ValidRegion(region string) bool { return regionPattern.MatchString(region) }

// Client uses the AWS SDK credential chain and the Bedrock Runtime endpoint.
type Client struct {
	// Provider is provider.name. "openai" calls Chat Completions, anything
	// else calls InvokeModel with the Anthropic Messages format.
	Provider string

	// Profile is the AWS profile to use, ahead of AWS_PROFILE and of
	// credentials in the environment. Empty leaves the choice to the AWS
	// SDK.
	Profile string

	// Region is empty to use the AWS SDK's region resolution.
	Region string

	// BaseURL replaces the region's endpoint, for example with a VPC
	// endpoint. It includes the path the SDK expects: none for anthropic,
	// /openai/v1 for openai.
	BaseURL string

	ReasoningEffort string
}

// Decide includes credential resolution in the hook's timeout.
func (c *Client) Decide(ctx context.Context, p llm.Prompt) (llm.Result, error) {
	if p.TimeoutMS > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(p.TimeoutMS)*time.Millisecond)
		defer cancel()
	}

	cfg, err := loadAWSConfig(ctx, c.Profile, c.Region)
	if err != nil {
		return llm.Result{}, err
	}

	// Both SDKs take the endpoint from the environment unless it is set
	// here. ANTHROPIC_BEDROCK_BASE_URL configures Claude Code and reaches
	// ccgate only because hooks inherit it.
	endpoint := fmt.Sprintf("https://bedrock-runtime.%s.amazonaws.com", cfg.Region)
	httpClient := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	if c.Provider == "openai" {
		client, err := openaibedrock.NewClient(ctx, openaibedrock.Config{
			Endpoint:               openaibedrock.EndpointRuntime,
			AWSRegion:              cfg.Region,
			AWSCredentialsProvider: cfg.Credentials,
			BaseURL:                cmp.Or(c.BaseURL, endpoint+"/openai/v1"),
		}, openaioption.WithHTTPClient(httpClient))
		if err != nil {
			return llm.Result{}, fmt.Errorf("configure Bedrock client: %w", err)
		}
		return openai.DecideWith(ctx, client, p, c.ReasoningEffort)
	}
	// WithConfig parses this variable before a later option can replace
	// the endpoint, so a malformed value would fail the request. Nothing
	// else in the process reads it, and ccgate exits after one decision.
	const sdkEndpointEnv = "ANTHROPIC_BEDROCK_BASE_URL"
	if err := os.Unsetenv(sdkEndpointEnv); err != nil {
		return llm.Result{}, fmt.Errorf("unset %s: %w", sdkEndpointEnv, err)
	}
	return anthropic.DecideOnBedrock(ctx, p, c.ReasoningEffort,
		anthropicoption.WithHTTPClient(httpClient),
		// The SDK copies this header into anthropic_version before signing.
		// InvokeModel requires the Bedrock API version, not the Claude API's.
		anthropicoption.WithHeader("anthropic-version", "bedrock-2023-05-31"),
		anthropicbedrock.WithConfig(cfg),
		anthropicoption.WithBaseURL(cmp.Or(c.BaseURL, endpoint)),
	)
}

// loadAWSConfig resolves the region and credentials. Failures are logged
// by class, because raw SDK errors may include output from
// credential_process, and returned as ErrCredentialsUnavailable.
func loadAWSConfig(ctx context.Context, profile, region string) (aws.Config, error) {
	// The Anthropic SDK gives this token unconditional precedence over
	// SigV4, even when a role or profile was explicitly selected.
	if os.Getenv("AWS_BEARER_TOKEN_BEDROCK") != "" {
		return aws.Config{}, credentialsUnavailable("bearer_token_set")
	}
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(region), config.WithSharedConfigProfile(profile))
	if err != nil {
		return aws.Config{}, credentialsUnavailable(classifyCredentialError(err))
	}
	if !ValidRegion(cfg.Region) {
		return aws.Config{}, credentialsUnavailable("region_missing")
	}
	// An IAM Identity Center profile can also provide an SSO bearer token.
	// The Bedrock request must use the role credentials exclusively.
	cfg.BearerAuthTokenProvider = nil
	if _, err := cfg.Credentials.Retrieve(ctx); err != nil {
		return aws.Config{}, credentialsUnavailable(classifyCredentialError(err))
	}
	return cfg, nil
}

func credentialsUnavailable(class string) error {
	slog.Warn("AWS credentials unavailable", "error_class", class)
	return ErrCredentialsUnavailable
}

// imdsServiceID is the service name in errors from the EC2 instance
// metadata service, the last source in the AWS credential chain.
const imdsServiceID = "ec2imds"

// classifyCredentialError maps an AWS SDK error to a secret-free label.
// docs/api-key-helper.md lists what to do about each one.
func classifyCredentialError(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	if _, ok := errors.AsType[config.SharedConfigProfileNotExistError](err); ok {
		return "profile_missing"
	}
	if _, ok := errors.AsType[*ssocreds.InvalidTokenError](err); ok {
		return "sso_login_required"
	}
	if _, ok := errors.AsType[*ssocreds.TokenExpiredError](err); ok {
		return "sso_login_required"
	}
	if _, ok := errors.AsType[*processcreds.ProviderError](err); ok {
		return "credential_process_failed"
	}
	if op, ok := errors.AsType[*smithy.OperationError](err); ok && op.ServiceID == imdsServiceID {
		return "credentials_missing"
	}
	if _, ok := errors.AsType[smithy.APIError](err); ok {
		return "aws_denied"
	}
	return "unknown"
}
