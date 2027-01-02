package metrics

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestNewToolInput(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		tool   string
		fields ToolInputFields
		raw    string
		want   ToolInputFields
	}{
		"MCP arguments are recorded": {
			tool: "mcp__dns__update_nameservers",
			raw:  `{"domain": "example.com", "nameservers": ["ns1.example.net", "ns2.example.net"], "ttl": 3600}`,
			want: ToolInputFields{Arguments: `{"domain":"example.com","nameservers":["ns1.example.net","ns2.example.net"],"ttl":3600}`},
		},
		"MCP tool with a path keeps its other arguments": {
			tool:   "mcp__files__share",
			fields: ToolInputFields{Path: "/tmp/a"},
			raw:    `{"path": "/tmp/a", "public": true}`,
			want:   ToolInputFields{Path: "/tmp/a", Arguments: `{"path":"/tmp/a","public":true}`},
		},
		"tool without a known field": {
			tool: "WebFetch",
			raw:  `{"url": "https://example.com/?a=1&b=2"}`,
			want: ToolInputFields{Arguments: `{"url":"https://example.com/?a=1&b=2"}`},
		},
		"file contents stay out": {
			tool:   "Write",
			fields: ToolInputFields{FilePath: "a.txt"},
			raw:    `{"file_path": "a.txt", "content": "private"}`,
			want:   ToolInputFields{FilePath: "a.txt"},
		},
		"secrets are removed at any depth": {
			tool: "mcp__api__call",
			raw:  `{"headers": {"Authorization": "Bearer x"}, "api_key": "y", "items": [{"accessToken": "z"}], "max_tokens": 5}`,
			want: ToolInputFields{Arguments: `{"api_key":"[REDACTED]","headers":{"Authorization":"[REDACTED]"},"items":[{"accessToken":"[REDACTED]"}],"max_tokens":5}`},
		},
		"no arguments": {
			tool: "mcp__api__ping",
			raw:  `{}`,
			want: ToolInputFields{},
		},
		"invalid JSON": {
			tool: "mcp__api__ping",
			raw:  `{"a":`,
			want: ToolInputFields{},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if got := NewToolInput(tt.tool, tt.fields, json.RawMessage(tt.raw)); got != tt.want {
				t.Errorf("NewToolInput() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestNewToolInputLongBodyKeepsOtherArguments(t *testing.T) {
	t.Parallel()
	raw, err := json.Marshal(map[string]string{"body": strings.Repeat("あ", 5000), "to": "team@example.com"})
	if err != nil {
		t.Fatal(err)
	}

	got := NewToolInput("mcp__mail__send", ToolInputFields{}, raw).Arguments

	var decoded map[string]string
	if err := json.Unmarshal([]byte(got), &decoded); err != nil {
		t.Fatalf("recorded arguments are not valid JSON: %v", err)
	}
	if decoded["to"] != "team@example.com" {
		t.Errorf("to = %q, want it kept", decoded["to"])
	}
	if n := strings.Count(decoded["body"], "あ"); n != maxArgumentLen {
		t.Errorf("body keeps %d characters, want %d", n, maxArgumentLen)
	}
}
