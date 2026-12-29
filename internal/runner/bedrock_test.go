package runner

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tak848/ccgate/internal/config"
	"github.com/tak848/ccgate/internal/llm"
)

type bedrockTransport func(*http.Request) (*http.Response, error)

func (f bedrockTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

// Isolate the chain from developer credentials, including container roles.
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
	t.Setenv("ANTHROPIC_API_KEY", "unrelated")
	t.Setenv("CCGATE_ANTHROPIC_API_KEY", "unrelated")
	t.Setenv("ANTHROPIC_BASE_URL", "https://proxy.invalid")
	t.Setenv("AWS_ENDPOINT_URL", "https://storage.invalid")
}

func TestBedrockDecision(t *testing.T) {
	const model = "us.anthropic.claude-haiku-4-5-20251001-v1:0"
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
				t.Setenv("AWS_ACCESS_KEY_ID", "DEMO")
				t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
				t.Setenv("AWS_SESSION_TOKEN", "session")
			}
			t.Setenv("AWS_REGION", "us-east-1")
			if tc.region != "" {
				t.Setenv("AWS_REGION", "eu-west-1")
			}

			dir := t.TempDir()
			path := filepath.Join(dir, "ccgate.jsonnet")
			data := `{provider: {name: 'bedrock', model: '` + model + `', aws_region: '` + tc.region + `'}, fallthrough_strategy: 'allow'}`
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

			previous := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = previous })
			calls := 0
			http.DefaultTransport = bedrockTransport(func(r *http.Request) (*http.Response, error) {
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

func TestBedrockCredentialFailure(t *testing.T) {
	for name, token := range map[string]string{"missing credentials": "", "conflicting bearer token": "unrelated"} {
		t.Run(name, func(t *testing.T) {
			isolateAWS(t)
			t.Setenv("AWS_BEARER_TOKEN_BEDROCK", token)
			if token != "" {
				t.Setenv("AWS_ACCESS_KEY_ID", "DEMO")
				t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
			}
			previous := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = previous })
			http.DefaultTransport = bedrockTransport(func(*http.Request) (*http.Response, error) {
				t.Fatal("an unsuccessful credential check must not send a request")
				return nil, nil
			})
			cfg := config.Default()
			cfg.Provider = config.ProviderConfig{Name: "bedrock", Model: "us.anthropic.claude-haiku-4-5-20251001-v1:0", AWSRegion: "us-east-1"}
			cfg.FallthroughStrategy = new(config.FallthroughStrategyAllow)
			_, ok, kind, reason, source, _, err := decide(t.Context(), cfg, HookInput{ToolName: "Read", Cwd: t.TempDir()}, runtimeOptions{targetName: "test"})
			if err != nil || ok || kind != llm.FallthroughKindCredentialUnavailable || reason != "aws_credentials" || source != "aws" {
				t.Fatalf("ok=%v kind=%s reason=%s source=%s err=%v", ok, kind, reason, source, err)
			}
		})
	}
}
