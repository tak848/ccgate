package prompt

import (
	"strings"
	"testing"
)

// The values are made up. They are put together here so that scanners do
// not take them for leaked credentials.
func TestSecretsAreMasked(t *testing.T) {
	t.Parallel()

	value := strings.Repeat("aB3", 12)
	cases := map[string]struct {
		call   string
		secret string
	}{
		"Anthropic key":        {`curl -H "x-api-key: ` + "sk-" + "ant-" + value + `"`, value},
		"GitHub token":         {"git clone https://x:" + "ghp" + "_" + value + "@github.com/acme/shop", value},
		"AWS key ID":           {"echo " + "AKIA" + "ABCDEFGHIJKLMNOP", "ABCDEFGHIJKLMNOP"},
		"bearer token":         {`curl -H "Authorization: Bearer ` + value + `"`, value},
		"environment variable": {"DB_PASSWORD=" + value + " ./migrate", value},
		"quoted variable":      {`export API_TOKEN="` + value + `"`, value},
		"flag":                 {"vault login --token " + value, value},
		"JSON argument":        {`{"client_secret": "` + value + `"}`, value},
		"password in a URL":    {"psql postgres://app:hunter2@db/shop", "hunter2"},
		"at the cut":           {strings.Repeat("x", maxToolInputRunes-20) + " --token " + value, value[:5]},
		"private key":          {"cat <<'E' > key\n-----BEGIN RSA " + "PRIVATE KEY-----\n" + value + "\n-----END RSA " + "PRIVATE KEY-----\nE", value},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if message := buildWith(t, []ConversationEntry{{Tool: "Bash", Input: tc.call}}).UserMessage(); strings.Contains(message, tc.secret) {
				t.Errorf("the secret is in the message:\n%s", message)
			}
		})
	}
}

func TestOrdinaryTextIsNotMasked(t *testing.T) {
	t.Parallel()

	for name, entry := range map[string]ConversationEntry{
		"a variable":             {Tool: "Bash", Input: `curl -H "Authorization: Bearer $API_TOKEN" --token "$TOKEN" https://example.com`},
		"a command substitution": {Tool: "Bash", Input: `GH_TOKEN=$(gh auth token) gh pr merge 12`},
		"a flag without a value": {Tool: "Bash", Input: "gh auth token --hostname github.com"},
		"a commit":               {Tool: "Bash", Input: "git push --force-with-lease origin feat/token-refresh"},
		"what the user wants":    {User: "token limit should be 40000. The api key: documentation is wrong, and the password reset flow needs a test"},
		"a URL":                  {User: "http://localhost:8080/search?q=shoes@home を見て"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if message := buildWith(t, []ConversationEntry{entry}).UserMessage(); strings.Contains(message, masked) {
				t.Errorf("something is masked:\n%s", message)
			}
		})
	}
}
