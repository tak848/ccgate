// Package bedrock runs ccgate's Claude classifier under an AWS identity.
package bedrock

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"time"

	sdkbedrock "github.com/anthropics/anthropic-sdk-go/v2/bedrock"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/aws/aws-sdk-go-v2/config"

	"github.com/tak848/ccgate/internal/llm"
	"github.com/tak848/ccgate/internal/llm/anthropic"
)

// ErrCredentialsUnavailable returns control to the tool's permission prompt.
// Raw SDK errors may include output from credential_process.
var ErrCredentialsUnavailable = errors.New("bedrock: AWS credentials unavailable")

var (
	regionPattern = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]+$`)
	modelPattern  = regexp.MustCompile(`^(arn:aws(-us-gov)?:bedrock:[a-z0-9-]+:[0-9]*:(foundation-model|inference-profile)/)?([a-z]+\.)?anthropic\.claude-[a-z0-9.:-]+$`)
)

// ValidRegion checks the region before the Anthropic SDK puts it in a URL.
func ValidRegion(region string) bool { return regionPattern.MatchString(region) }

// ValidModel accepts Claude IDs, including geographic and global profiles.
func ValidModel(model string) bool { return modelPattern.MatchString(model) }

// Client uses the AWS SDK credential chain and the Bedrock Runtime endpoint.
type Client struct {
	Region          string
	ReasoningEffort string
}

// Decide includes credential resolution in the hook's timeout.
func (c *Client) Decide(ctx context.Context, p llm.Prompt) (llm.Result, error) {
	if p.TimeoutMS > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(p.TimeoutMS)*time.Millisecond)
		defer cancel()
	}

	// The SDK gives this token unconditional precedence over SigV4, even
	// when a role or profile was explicitly selected.
	if os.Getenv("AWS_BEARER_TOKEN_BEDROCK") != "" {
		slog.Warn("unset AWS_BEARER_TOKEN_BEDROCK to use Bedrock with IAM")
		return llm.Result{}, ErrCredentialsUnavailable
	}

	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(c.Region))
	if err != nil {
		slog.Warn("cannot load AWS configuration")
		return llm.Result{}, ErrCredentialsUnavailable
	}
	if !ValidRegion(cfg.Region) {
		slog.Warn("set provider.aws_region or AWS_REGION to a valid Bedrock region")
		return llm.Result{}, ErrCredentialsUnavailable
	}
	// An IAM Identity Center profile can also provide an SSO bearer token.
	// The Bedrock request must use the role credentials exclusively.
	cfg.BearerAuthTokenProvider = nil
	if _, err := cfg.Credentials.Retrieve(ctx); err != nil {
		return llm.Result{}, ErrCredentialsUnavailable
	}

	// The SDK copies this header into anthropic_version before signing.
	// InvokeModel requires the Bedrock API version, not the Claude API's.
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return anthropic.DecideWithOptions(ctx, p, c.ReasoningEffort,
		option.WithHTTPClient(client),
		option.WithHeader("anthropic-version", "bedrock-2023-05-31"),
		sdkbedrock.WithConfig(cfg),
	)
}
