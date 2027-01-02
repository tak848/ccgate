package runner

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tak848/ccgate/internal/config"
	"github.com/tak848/ccgate/internal/llm"
)

const (
	testClaudeModel = "us.anthropic.claude-haiku-4-5-20251001-v1:0"
	testGPTModel    = "us.openai.gpt-6-luna"
)

type bedrockTransport func(*http.Request) (*http.Response, error)

func (f bedrockTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func setBedrockTransport(t *testing.T, f bedrockTransport) {
	t.Helper()
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = f
}

// Isolate the chain from developer credentials, including container roles,
// and set every variable that could redirect a request or add a key to it.
func isolateAWS(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"AWS_PROFILE", "AWS_DEFAULT_PROFILE", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY",
		"AWS_SESSION_TOKEN", "AWS_WEB_IDENTITY_TOKEN_FILE", "AWS_ROLE_ARN",
		"AWS_CONTAINER_CREDENTIALS_FULL_URI", "AWS_CONTAINER_CREDENTIALS_RELATIVE_URI",
		"AWS_BEARER_TOKEN_BEDROCK", "AWS_REGION", "AWS_DEFAULT_REGION",
	} {
		t.Setenv(key, "")
	}
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "credentials"))
	for _, key := range []string{"ANTHROPIC_API_KEY", "CCGATE_ANTHROPIC_API_KEY", "OPENAI_API_KEY", "CCGATE_OPENAI_API_KEY"} {
		t.Setenv(key, "unrelated")
	}
	for _, key := range []string{"ANTHROPIC_BASE_URL", "ANTHROPIC_BEDROCK_BASE_URL", "OPENAI_BASE_URL", "AWS_BEDROCK_BASE_URL", "AWS_ENDPOINT_URL"} {
		t.Setenv(key, "https://proxy.invalid")
	}
}

func setAWSKeys(t *testing.T) {
	t.Helper()
	t.Setenv("AWS_ACCESS_KEY_ID", "DEMO")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("AWS_SESSION_TOKEN", "session")
}

func bedrockConfig(provider, model, baseURL string) config.Config {
	cfg := config.Default()
	cfg.Provider = config.ProviderConfig{
		Name: provider, Model: model, BaseURL: baseURL,
		Auth: &config.AuthConfig{Type: config.AuthTypeBedrock, Region: "us-east-1"},
	}
	return cfg
}

func TestBedrockDecision(t *testing.T) {
	const model = testClaudeModel
	for name, tc := range map[string]struct {
		region   string
		profile  bool
		status   int
		stop     string
		userRole bool
		wantKind string
	}{
		"region override and temporary credentials":    {region: "us-east-1", status: 200, stop: "end_turn"},
		"environment region and named profile":         {profile: true, status: 200, stop: "end_turn"},
		"denied role leaves the decision to the user":  {status: 403, wantKind: llm.FallthroughKindCredentialUnavailable},
		"cut-off decision cannot be promoted to allow": {status: 200, stop: "max_tokens", wantKind: llm.FallthroughKindAPIUnusable},
		"unfinished response":                          {status: 200, wantKind: llm.FallthroughKindAPIUnusable},
		"tool turn is not a decision":                  {status: 200, stop: "tool_use", wantKind: llm.FallthroughKindAPIUnusable},
		"unexpected response role":                     {status: 200, stop: "end_turn", userRole: true, wantKind: llm.FallthroughKindAPIUnusable},
		"context window limit":                         {status: 200, stop: "model_context_window_exceeded", wantKind: llm.FallthroughKindAPIUnusable},
		"paused model turn":                            {status: 200, stop: "pause_turn", wantKind: llm.FallthroughKindAPIUnusable},
	} {
		t.Run(name, func(t *testing.T) {
			isolateAWS(t)
			if tc.profile {
				t.Setenv("AWS_PROFILE", "demo")
				data := "[demo]\naws_access_key_id=DEMO\naws_secret_access_key=test\naws_session_token=session\n"
				if err := os.WriteFile(os.Getenv("AWS_SHARED_CREDENTIALS_FILE"), []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			} else {
				setAWSKeys(t)
			}
			t.Setenv("AWS_REGION", "us-east-1")
			if tc.region != "" {
				t.Setenv("AWS_REGION", "eu-west-1")
			}

			dir := t.TempDir()
			path := filepath.Join(dir, "ccgate.jsonnet")
			data := `{provider: {name: 'anthropic', model: '` + model + `', auth: {type: 'bedrock', region: '` + tc.region + `'}}, fallthrough_strategy: 'allow'}`
			if err := os.WriteFile(path, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			loaded, err := config.Load(config.LoadOptions{
				EmbedDefaults:    `{provider: {name:'anthropic', model:'default', base_url:'https://old.invalid'}}`,
				GlobalConfigPath: path,
			}, dir)
			if err != nil {
				t.Fatal(err)
			}

			calls := 0
			setBedrockTransport(t, func(r *http.Request) (*http.Response, error) {
				calls++
				if r.Method != "POST" || r.URL.Scheme != "https" || r.URL.Host != "bedrock-runtime.us-east-1.amazonaws.com" ||
					r.URL.Path != "/model/"+model+"/invoke" {
					t.Fatalf("unexpected Bedrock route %s %s", r.Method, r.URL)
				}
				auth := r.Header.Get("Authorization")
				if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=DEMO/") || !strings.Contains(auth, "/us-east-1/bedrock/aws4_request") ||
					r.Header.Get("X-Amz-Security-Token") != "session" || r.Header.Get("X-Api-Key") != "" {
					t.Fatal("expected SigV4 and only the selected AWS identity")
				}
				var body struct {
					Version  string                `json:"anthropic_version"`
					Model    string                `json:"model"`
					Thinking struct{ Type string } `json:"thinking"`
					Output   struct {
						Format struct {
							Schema struct{ Properties json.RawMessage }
						}
					} `json:"output_config"`
				}
				defer r.Body.Close()
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Fatal(err)
				}
				props := string(body.Output.Format.Schema.Properties)
				reason, behavior, deny := strings.Index(props, `"reason":`), strings.Index(props, `"behavior":`), strings.Index(props, `"deny_message":`)
				if body.Version != "bedrock-2023-05-31" || body.Model != "" || body.Thinking.Type != "disabled" ||
					reason < 0 || reason >= behavior || behavior >= deny {
					t.Fatalf("invalid InvokeModel body or schema order: %+v", body)
				}
				reply := `{"type":"message","role":"assistant","stop_reason":"` + tc.stop + `","usage":{"input_tokens":10,"output_tokens":5},"content":[{"type":"text","text":"{\"reason\":\"read\",\"behavior\":\"allow\",\"deny_message\":\"\"}"}]}`
				if tc.userRole {
					reply = strings.Replace(reply, `"role":"assistant"`, `"role":"user"`, 1)
				}
				if tc.status == 403 {
					reply = `{"message":"not authorized"}`
				}
				return &http.Response{
					StatusCode: tc.status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(reply)), Request: r,
				}, nil
			})
			d, ok, kind, reason, source, usage, err := decide(t.Context(), loaded.Config, HookInput{ToolName: "Read", Cwd: dir}, runtimeOptions{targetName: "test"})
			if err != nil || calls != 1 || kind != tc.wantKind || ok != (tc.wantKind == "") {
				t.Fatalf("decision=%v kind=%q calls=%d err=%v", ok, kind, calls, err)
			}
			if tc.status == 403 {
				if reason != "provider_auth" || source != "aws" {
					t.Fatalf("reason/source=%s/%s", reason, source)
				}
			} else if usage == nil || usage.InputTokens != 10 || usage.OutputTokens != 5 || (ok && d.Behavior != llm.BehaviorAllow) {
				t.Fatalf("decision=%+v usage=%+v", d, usage)
			}
		})
	}
}

// provider.name selects the API and provider.base_url the endpoint. Nothing
// is guessed from the model, and no environment variable changes either.
//
//nolint:paralleltest // sets the variables that the AWS SDK reads
func TestBedrockRoute(t *testing.T) {
	const (
		host        = "https://bedrock-runtime.us-east-1.amazonaws.com"
		vpcEndpoint = "https://vpce-123.bedrock-runtime.us-east-1.vpce.amazonaws.com"
		profileARN  = "arn:aws:bedrock:us-east-1:123456789012:application-inference-profile/abc123def456"
		claudeReply = `{"type":"message","role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"{\"reason\":\"read\",\"behavior\":\"allow\"}"}]}`
		chatReply   = `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"{\"reason\":\"read\",\"behavior\":\"allow\"}"}}]}`
	)
	for name, tc := range map[string]struct {
		provider, model, baseURL string
		want, reply              string
	}{
		"anthropic":                       {"anthropic", testClaudeModel, "", host + "/model/" + testClaudeModel + "/invoke", claudeReply},
		"anthropic, opaque profile ARN":   {"anthropic", profileARN, "", host + "/model/" + profileARN + "/invoke", claudeReply},
		"anthropic, custom endpoint":      {"anthropic", testClaudeModel, vpcEndpoint, vpcEndpoint + "/model/" + testClaudeModel + "/invoke", claudeReply},
		"openai":                          {"openai", testGPTModel, "", host + "/openai/v1/chat/completions", chatReply},
		"openai, custom endpoint":         {"openai", testGPTModel, vpcEndpoint + "/openai/v1", vpcEndpoint + "/openai/v1/chat/completions", chatReply},
		"provider name in another casing": {"OpenAI", testGPTModel, "", host + "/openai/v1/chat/completions", chatReply},
	} {
		t.Run(name, func(t *testing.T) {
			isolateAWS(t)
			setAWSKeys(t)
			setBedrockTransport(t, func(r *http.Request) (*http.Response, error) {
				if got := r.URL.Scheme + "://" + r.URL.Host + r.URL.Path; got != tc.want {
					t.Errorf("request went to %s, want %s", got, tc.want)
				}
				if auth := r.Header.Get("Authorization"); !strings.Contains(auth, "Credential=DEMO/") || !strings.Contains(auth, "/us-east-1/bedrock/aws4_request") ||
					r.Header.Get("X-Amz-Security-Token") != "session" {
					t.Error("request is not signed for Bedrock with the AWS identity")
				}
				return &http.Response{
					StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(tc.reply)), Request: r,
				}, nil
			})
			cfg := bedrockConfig(tc.provider, tc.model, tc.baseURL)
			if err := cfg.Validate(); err != nil {
				t.Fatal(err)
			}
			d, ok, _, _, _, _, err := decide(t.Context(), cfg, HookInput{ToolName: "Read", Cwd: t.TempDir()}, runtimeOptions{targetName: "test"})
			if err != nil || !ok || d.Behavior != llm.BehaviorAllow {
				t.Fatalf("decision=%+v ok=%v err=%v", d, ok, err)
			}
		})
	}
}

// The SDKs read these variables, and the Anthropic one fails on a value
// that it cannot parse.
func TestBedrockIgnoresMalformedEndpointVariables(t *testing.T) {
	for provider, model := range map[string]string{"anthropic": testClaudeModel, "openai": testGPTModel} {
		t.Run(provider, func(t *testing.T) {
			isolateAWS(t)
			setAWSKeys(t)
			t.Setenv("ANTHROPIC_BEDROCK_BASE_URL", "https://%zz.invalid")
			t.Setenv("AWS_BEDROCK_BASE_URL", "https://%zz.invalid")
			var host string
			setBedrockTransport(t, func(r *http.Request) (*http.Response, error) {
				host = r.URL.Host
				return &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}")), Request: r}, nil
			})
			_, _, _, _, _, _, err := decide(t.Context(), bedrockConfig(provider, model, ""), HookInput{ToolName: "Read", Cwd: t.TempDir()}, runtimeOptions{targetName: "test"})
			if want := "bedrock-runtime.us-east-1.amazonaws.com"; err != nil || host != want {
				t.Fatalf("host=%q err=%v, want a request to %s", host, err, want)
			}
		})
	}
}

//nolint:paralleltest // sets the variables that the AWS SDK reads
func TestBedrockErrorReason(t *testing.T) {
	const (
		message = "The provided model identifier is invalid."
		awsBody = `{"message":"` + message + `"}`
		denied  = "the model is not available for this account"
		// AWS echoes the signed headers when the signature is wrong.
		token     = "SESSION-TOKEN"
		signature = `The Canonical String should have been 'x-amz-security-token:` + token + `'`
	)
	for name, tc := range map[string]struct {
		provider  string
		model     string
		status    int
		errorType string
		body      string
		wantErr   []string
		wantLog   []string
	}{
		"InvokeModel rejects the request": {
			provider: "anthropic", model: testClaudeModel, status: 400, errorType: "ValidationException:http://internal.amazon.com/", body: awsBody,
			wantErr: []string{"bedrock API error (status 400)", "type=ValidationException: " + message, "req-123"},
		},
		"Chat Completions rejects the request": {
			provider: "openai", model: testGPTModel, status: 400, body: `{"error":{"type":"invalid_request_error","message":"` + message + `"}}`,
			wantErr: []string{"bedrock API error (status 400)", "type=invalid_request_error: " + message, "req-123"},
		},
		"InvokeModel denies access": {
			provider: "anthropic", model: testClaudeModel, status: 403, errorType: "AccessDeniedException:http://internal.amazon.com/", body: `{"message":"` + denied + `"}`,
			wantLog: []string{"status=403", "error_type=AccessDeniedException", "request_id=req-123", denied},
		},
		"Chat Completions denies access": {
			provider: "openai", model: testGPTModel, status: 403, body: `{"error":{"type":"permission_denied_error","message":"` + denied + `"}}`,
			wantLog: []string{"status=403", "error_type=permission_denied_error", "request_id=req-123", denied},
		},
		"InvokeModel rejects the signature": {
			provider: "anthropic", model: testClaudeModel, status: 403, errorType: "InvalidSignatureException", body: `{"message":"` + signature + `"}`,
			wantLog: []string{"status=403", "error_type=InvalidSignatureException", "request_id=req-123"},
		},
		"Chat Completions rejects the signature": {
			provider: "openai", model: testGPTModel, status: 401, body: `{"error":{"type":"permission_denied_error","message":"` + signature + `"}}`,
			wantLog: []string{"status=401", "request_id=req-123"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			isolateAWS(t)
			setAWSKeys(t)
			previousLog := slog.Default()
			t.Cleanup(func() { slog.SetDefault(previousLog) })
			var logs bytes.Buffer
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
			setBedrockTransport(t, func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: tc.status,
					Header:     http.Header{"Content-Type": {"application/json"}, "X-Amzn-Errortype": {tc.errorType}, "X-Amzn-Requestid": {"req-123"}},
					Body:       io.NopCloser(strings.NewReader(tc.body)),
					Request:    r,
				}, nil
			})
			_, _, _, _, _, _, err := decide(t.Context(), bedrockConfig(tc.provider, tc.model, ""), HookInput{ToolName: "Read", Cwd: t.TempDir()}, runtimeOptions{targetName: "test"})
			if (err != nil) != (tc.wantErr != nil) {
				t.Fatalf("err = %v, want error = %v", err, tc.wantErr != nil)
			}
			for _, want := range tc.wantErr {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("err = %q, want substring %q", err, want)
				}
			}
			for _, want := range tc.wantLog {
				if !strings.Contains(logs.String(), want) {
					t.Errorf("log = %q, want substring %q", logs.String(), want)
				}
			}
			if strings.Contains(logs.String(), token) {
				t.Errorf("log = %q, must not contain the session token", logs.String())
			}
		})
	}
}

func TestBedrockCredentialFailure(t *testing.T) {
	for name, token := range map[string]string{"missing credentials": "", "conflicting bearer token": "unrelated"} {
		t.Run(name, func(t *testing.T) {
			isolateAWS(t)
			t.Setenv("AWS_BEARER_TOKEN_BEDROCK", token)
			if token != "" {
				setAWSKeys(t)
			}
			setBedrockTransport(t, func(*http.Request) (*http.Response, error) {
				t.Fatal("an unsuccessful credential check must not send a request")
				return nil, nil
			})
			cfg := bedrockConfig("anthropic", testClaudeModel, "")
			cfg.FallthroughStrategy = new(config.FallthroughStrategyAllow)
			_, ok, kind, reason, source, _, err := decide(t.Context(), cfg, HookInput{ToolName: "Read", Cwd: t.TempDir()}, runtimeOptions{targetName: "test"})
			if err != nil || ok || kind != llm.FallthroughKindCredentialUnavailable || reason != "aws_credentials" || source != "aws" {
				t.Fatalf("ok=%v kind=%s reason=%s source=%s err=%v", ok, kind, reason, source, err)
			}
		})
	}
}

// auth.profile keeps ccgate on its own AWS identity while the tool that
// runs the hook, whose environment it inherits, uses another one.
func TestBedrockProfile(t *testing.T) {
	const (
		credentials = "[work]\naws_access_key_id=WORK\naws_secret_access_key=test\n[ccgate]\naws_access_key_id=CCGATE\naws_secret_access_key=test\n"
		awsConfig   = "[profile work]\nregion=eu-west-1\n[profile ccgate]\nregion=us-west-2\n"
	)
	for name, tc := range map[string]struct {
		profile, region string
		env             map[string]string
		wantScope       string // access key and region in the signature
	}{
		"AWS_PROFILE without auth.profile": {env: map[string]string{"AWS_PROFILE": "work"}, wantScope: "WORK/eu-west-1"},
		"auth.profile alone":               {profile: "ccgate", wantScope: "CCGATE/us-west-2"},
		"auth.profile over AWS_PROFILE":    {profile: "ccgate", env: map[string]string{"AWS_PROFILE": "work"}, wantScope: "CCGATE/us-west-2"},
		"auth.profile over access keys": {
			profile: "ccgate", env: map[string]string{"AWS_ACCESS_KEY_ID": "ENV", "AWS_SECRET_ACCESS_KEY": "test", "AWS_SESSION_TOKEN": "session"},
			wantScope: "CCGATE/us-west-2",
		},
		"auth.region over the profile's": {profile: "ccgate", region: "us-east-1", wantScope: "CCGATE/us-east-1"},
	} {
		for provider, model := range map[string]string{"anthropic": testClaudeModel, "openai": testGPTModel} {
			t.Run(name+"/"+provider, func(t *testing.T) {
				isolateAWS(t)
				for file, data := range map[string]string{os.Getenv("AWS_SHARED_CREDENTIALS_FILE"): credentials, os.Getenv("AWS_CONFIG_FILE"): awsConfig} {
					if err := os.WriteFile(file, []byte(data), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				for k, v := range tc.env {
					t.Setenv(k, v)
				}
				var got string
				setBedrockTransport(t, func(r *http.Request) (*http.Response, error) {
					// Credential=<key>/<date>/<region>/bedrock/aws4_request
					_, scope, _ := strings.Cut(r.Header.Get("Authorization"), "Credential=")
					if parts := strings.Split(scope, "/"); len(parts) > 2 {
						got = parts[0] + "/" + parts[2]
					}
					return &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}")), Request: r}, nil
				})
				cfg := bedrockConfig(provider, model, "")
				cfg.Provider.Auth.Profile, cfg.Provider.Auth.Region = tc.profile, tc.region
				if err := cfg.Validate(); err != nil {
					t.Fatal(err)
				}
				if _, _, _, _, _, _, err := decide(t.Context(), cfg, HookInput{ToolName: "Read", Cwd: t.TempDir()}, runtimeOptions{targetName: "test"}); err != nil {
					t.Fatal(err)
				}
				if got != tc.wantScope {
					t.Errorf("signed as %q, want %q", got, tc.wantScope)
				}
			})
		}
	}
}
