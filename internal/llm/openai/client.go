// Package openai implements llm.Provider against the OpenAI Chat
// Completions API. The client is target-agnostic: callers build their
// own Prompt and feed it through Decide.
package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	openaigo "github.com/openai/openai-go/v4"
	"github.com/openai/openai-go/v4/option"
	"github.com/openai/openai-go/v4/packages/param"
	"github.com/openai/openai-go/v4/shared"

	"github.com/tak848/ccgate/internal/llm"
)

const (
	maxTokens  = 4096
	maxRetries = 5
)

// ErrNoAPIKey is returned by Decide when neither
// CCGATE_OPENAI_API_KEY nor OPENAI_API_KEY is set.
var ErrNoAPIKey = errors.New("openai: no API key set (CCGATE_OPENAI_API_KEY / OPENAI_API_KEY)")

// Client is a stateless wrapper around the OpenAI SDK that implements
// llm.Provider. APIKey is required; BaseURL lets callers point the
// client at a compatible endpoint (e.g. Gemini, local LLMs).
type Client struct {
	APIKey  string
	BaseURL string

	// ReasoningEffort goes out verbatim as `reasoning_effort`. Empty
	// omits the parameter, which is the escape hatch for models that
	// reject it outright — omitting is not the same as "none", since
	// a reasoning model with no effort set falls back to its own
	// default (medium for GPT-5.6).
	ReasoningEffort string

	// HTTPClient replaces the SDK's default HTTP client when set.
	// Requests to an http:// loopback address do not use it: the SDK
	// sends those over its own direct connection.
	HTTPClient *http.Client
}

// Decide sends a single classification request and parses the
// structured response into llm.Result.
func (c *Client) Decide(ctx context.Context, p llm.Prompt) (llm.Result, error) {
	if c.APIKey == "" {
		return llm.Result{}, ErrNoAPIKey
	}

	if p.TimeoutMS > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(p.TimeoutMS)*time.Millisecond)
		defer cancel()
	}

	opts := []option.RequestOption{
		option.WithAPIKey(c.APIKey),
		// The SDK refuses to send an API key over http:// by default.
		// This lifts that for localhost and loopback IPs only, where a
		// proxy or an LLM on the same machine listens.
		option.WithUnsafeAllowHTTP(),
	}
	if c.BaseURL != "" {
		opts = append(opts, option.WithBaseURL(c.BaseURL))
	}
	if c.HTTPClient != nil {
		opts = append(opts, option.WithHTTPClient(c.HTTPClient))
	}
	return DecideWith(ctx, openaigo.NewClient(opts...), p, c.ReasoningEffort)
}

// DecideWith is Decide for an SDK client that already has its endpoint
// and credentials. The caller applies the deadline.
func DecideWith(ctx context.Context, client openaigo.Client, p llm.Prompt, reasoningEffort string) (llm.Result, error) {
	// json.RawMessage keeps the schema's property order (reason first)
	// intact on the wire; a map[string]any would be re-sorted
	// alphabetically by the JSON encoder. See llm.OutputSchemaRaw.
	schema, err := llm.OutputSchemaRaw()
	if err != nil {
		return llm.Result{}, fmt.Errorf("generate output schema: %w", err)
	}

	// No Temperature: sampling params are left at whatever the model
	// defaults to. Pinning temperature=0 is rejected outright by
	// newer models ("does not support 0 with this model. Only the
	// default (1) value is supported"), and there is no single value
	// that every model accepts — omission is the only portable shape.
	params := openaigo.ChatCompletionNewParams{
		Model: openaigo.ChatModel(p.Model),
		Messages: []openaigo.ChatCompletionMessageParamUnion{
			openaigo.SystemMessage(p.System),
			openaigo.UserMessage(p.UserMessage()),
		},
		ResponseFormat: openaigo.ChatCompletionNewParamsResponseFormatUnion{
			OfJSONSchema: &openaigo.ResponseFormatJSONSchemaParam{
				JSONSchema: openaigo.ResponseFormatJSONSchemaJSONSchemaParam{
					Name:   "permission_decision",
					Strict: param.NewOpt(true),
					Schema: schema,
				},
			},
		},
		MaxCompletionTokens: param.NewOpt(int64(maxTokens)),
	}
	if reasoningEffort != llm.ReasoningEffortOff {
		params.ReasoningEffort = shared.ReasoningEffort(reasoningEffort)
	}

	message, err := client.Chat.Completions.New(ctx, params, option.WithMaxRetries(maxRetries))
	if err != nil {
		return llm.Result{}, fmt.Errorf("openai API: %w", err)
	}

	usage := &llm.Usage{
		InputTokens:       message.Usage.PromptTokens,
		CachedInputTokens: message.Usage.PromptTokensDetails.CachedTokens,
		OutputTokens:      message.Usage.CompletionTokens,
	}

	if len(message.Choices) == 0 {
		slog.Warn("openai response had no choices")
		return llm.Result{Usage: usage, Unusable: true}, nil
	}

	choice := message.Choices[0]
	switch choice.FinishReason {
	case "length", "content_filter":
		slog.Warn("openai response truncated or filtered", "finish_reason", choice.FinishReason)
		return llm.Result{Usage: usage, Unusable: true}, nil
	}

	text := strings.TrimSpace(choice.Message.Content)
	slog.Info("openai response", "raw", text)
	if text == "" {
		slog.Warn("openai response had no text content")
		return llm.Result{Usage: usage, Unusable: true}, nil
	}

	// Amazon Bedrock puts the reasoning of gpt-oss in front of the JSON.
	// Cut at the first closing tag, so that a verdict inside the
	// reasoning leaves trailing text and fails to parse.
	if reasoning, ok := strings.CutPrefix(text, "<reasoning>"); ok {
		_, text, _ = strings.Cut(reasoning, "</reasoning>")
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
