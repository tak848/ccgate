package bedrock

import (
	"errors"
	"io"
	"net/http"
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

func TestDecideIsolatesDestination(t *testing.T) {
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "credentials"))
	t.Setenv("AWS_BEARER_TOKEN_BEDROCK", "")
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_DEFAULT_PROFILE", "")
	t.Setenv("AWS_ACCESS_KEY_ID", "DEMO")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_DEFAULT_REGION", "")

	for name, tc := range map[string]struct {
		region string
		calls  int
	}{
		"no region":                           {},
		"invalid host in environment":         {region: "us-east-1.example.com/proxy"},
		"redirect stays on the original host": {region: "us-east-1", calls: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("AWS_REGION", tc.region)
			previous := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = previous })
			transport := &redirectTransport{}
			http.DefaultTransport = transport

			c := &Client{}
			_, err := c.Decide(t.Context(), llm.Prompt{System: "Classify", User: "Read", Model: "us.anthropic.claude-haiku-4-5-20251001-v1:0", TimeoutMS: 1000})
			if err == nil || transport.calls != tc.calls || (tc.calls == 0 && !errors.Is(err, ErrCredentialsUnavailable)) {
				t.Fatalf("calls=%d, error=%v", transport.calls, err)
			}
		})
	}
}
