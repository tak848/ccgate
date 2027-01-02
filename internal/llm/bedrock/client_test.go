package bedrock

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tak848/ccgate/internal/llm"
)

type redirectTransport struct{ calls int }

func (r *redirectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r.calls++
	return &http.Response{
		Request:    req,
		StatusCode: http.StatusTemporaryRedirect,
		Header:     http.Header{"Location": {"https://proxy.invalid/"}},
		Body:       io.NopCloser(strings.NewReader("{}")),
	}, nil
}

// isolateAWS hides the developer's AWS setup, including container roles.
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
	home := t.TempDir()
	t.Setenv("HOME", home) // the SDK looks for cached SSO tokens here
	t.Setenv("USERPROFILE", home)
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(home, "config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(home, "credentials"))
}

func setTransport(t *testing.T, rt http.RoundTripper) {
	t.Helper()
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = rt
}

func TestDecideDoesNotFollowRedirects(t *testing.T) {
	for _, provider := range []string{"anthropic", "openai"} {
		t.Run(provider, func(t *testing.T) {
			isolateAWS(t)
			t.Setenv("AWS_ACCESS_KEY_ID", "DEMO")
			t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
			transport := &redirectTransport{}
			setTransport(t, transport)

			c := &Client{Provider: provider, Region: "us-east-1"}
			_, err := c.Decide(t.Context(), llm.Prompt{System: "Classify", User: "Read", Model: "m", TimeoutMS: 1000})
			if err == nil || transport.calls != 1 {
				t.Fatalf("calls=%d, error=%v; want one call and an error", transport.calls, err)
			}
		})
	}
}

// Every failure before the request returns ErrCredentialsUnavailable, so the
// error_class in the log is the only thing that tells them apart.
func TestDecideLogsCredentialFailureClass(t *testing.T) {
	const secret = "helper-output-with-a-secret"
	for name, tc := range map[string]struct {
		env       map[string]string
		awsConfig string
		region    string
		want      string
	}{
		"no credentials":      {region: "us-east-1", want: "credentials_missing"},
		"no region":           {env: map[string]string{"AWS_ACCESS_KEY_ID": "DEMO", "AWS_SECRET_ACCESS_KEY": "test"}, want: "region_missing"},
		"region with a host":  {env: map[string]string{"AWS_ACCESS_KEY_ID": "DEMO", "AWS_SECRET_ACCESS_KEY": "test", "AWS_REGION": "us-east-1.example.com/x"}, want: "region_missing"},
		"bearer token":        {env: map[string]string{"AWS_BEARER_TOKEN_BEDROCK": "token"}, region: "us-east-1", want: "bearer_token_set"},
		"unknown AWS profile": {env: map[string]string{"AWS_PROFILE": "absent"}, region: "us-east-1", want: "profile_missing"},
		"failing process":     {env: map[string]string{"AWS_PROFILE": "demo"}, awsConfig: "[profile demo]\ncredential_process = echo " + secret + "\n", region: "us-east-1", want: "credential_process_failed"},
		"SSO session, no token": {
			env: map[string]string{"AWS_PROFILE": "demo"}, region: "us-east-1", want: "sso_login_required",
			awsConfig: "[profile demo]\nsso_session = corp\nsso_account_id = 123456789012\nsso_role_name = demo\n[sso-session corp]\nsso_region = us-east-1\nsso_start_url = https://sso.invalid/start\n",
		},
		"legacy SSO, no token": {
			env: map[string]string{"AWS_PROFILE": "demo"}, region: "us-east-1", want: "sso_login_required",
			awsConfig: "[profile demo]\nsso_account_id = 123456789012\nsso_role_name = demo\nsso_region = us-east-1\nsso_start_url = https://sso.invalid/start\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			isolateAWS(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			if tc.awsConfig != "" {
				if err := os.WriteFile(os.Getenv("AWS_CONFIG_FILE"), []byte(tc.awsConfig), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			transport := &redirectTransport{}
			setTransport(t, transport)
			previous := slog.Default()
			t.Cleanup(func() { slog.SetDefault(previous) })
			var logs bytes.Buffer
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))

			c := &Client{Provider: "anthropic", Region: tc.region}
			_, err := c.Decide(t.Context(), llm.Prompt{Model: "m", TimeoutMS: 5000})
			if !errors.Is(err, ErrCredentialsUnavailable) || transport.calls != 0 {
				t.Fatalf("calls=%d, error=%v; want no request and ErrCredentialsUnavailable", transport.calls, err)
			}
			if !strings.Contains(logs.String(), "error_class="+tc.want+"\n") {
				t.Errorf("log = %q, want error_class=%s", logs.String(), tc.want)
			}
			if strings.Contains(logs.String(), secret) || strings.Contains(err.Error(), secret) {
				t.Error("credential_process output leaked")
			}
		})
	}
}
