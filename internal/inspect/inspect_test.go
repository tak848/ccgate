package inspect

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tak848/ccgate/internal/cmd/claude"
	"github.com/tak848/ccgate/internal/config"
	"github.com/tak848/ccgate/internal/metrics"
	"github.com/tak848/ccgate/internal/runner"
)

// setup is Claude Code with a home directory and an LLM of its own.
type setup struct {
	runner.Target
	dir, settings, global, records string
	// requests holds the bodies that the LLM got.
	requests *[]string
}

// newSetup starts an LLM that answers with the status and the verdict.
func newSetup(t *testing.T, status int, verdict string) setup {
	t.Helper()
	dir := t.TempDir()
	s := setup{
		Target: claude.Target(), dir: dir, requests: &[]string{},
		settings: filepath.Join(dir, "settings.json"),
		global:   filepath.Join(dir, "ccgate.jsonnet"),
		records:  filepath.Join(dir, "metrics.jsonl"),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read the request: %v", err)
		}
		*s.requests = append(*s.requests, string(body))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "msg", "type": "message", "role": "assistant", "model": "test", "stop_reason": "end_turn",
			"content": []map[string]any{{"type": "text", "text": verdict}},
			"usage":   map[string]any{"input_tokens": 1, "output_tokens": 1},
		})
	}))
	t.Cleanup(srv.Close)

	key := filepath.Join(dir, "key")
	writeFile(t, key, "test-key")
	writeFile(t, s.global, s.config(t, srv.URL, key, nil))
	writeFile(t, filepath.Join(dir, "other.jsonnet"), s.config(t, srv.URL, key, []string{"Pushing is always fine."}))
	s.Options = append(s.Options, runner.WithHookFiles(func(string) []string { return []string{s.settings} }))
	s.LoadOptions = func() (config.LoadOptions, error) {
		return config.LoadOptions{
			GlobalConfigPath: s.global, EmbedDefaults: claude.Defaults(),
			ProjectLocalRelativePaths: []string{"ccgate.local.jsonnet"},
			DefaultLogPath:            filepath.Join(dir, "ccgate.log"), DefaultMetricsPath: s.records,
		}, nil
	}
	return s
}

func (s setup) config(t *testing.T, url, key string, allow []string) string {
	t.Helper()
	data, err := json.Marshal(map[string]any{
		"append_allow": append([]string{}, allow...),
		"provider":     map[string]any{"name": "anthropic", "model": "test", "base_url": url, "auth": map[string]string{"type": "file", "path": key}},
	})
	if err != nil {
		t.Fatalf("marshal the config: %v", err)
	}
	return string(data)
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func appendLine(t *testing.T, path, line string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	_, writeErr := f.WriteString(line + "\n")
	if err := errors.Join(writeErr, f.Close()); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// TestDeniedRequestCanBeFoundAndJudgedAgain follows the way an agent takes
// after a deny: from the message to the record, and on to other rules.
func TestDeniedRequestCanBeFoundAndJudgedAgain(t *testing.T) {
	t.Parallel()

	s := newSetup(t, http.StatusOK, `{"reason":"not requested","user_request":"","behavior":"deny","deny_message":"The user did not ask for it."}`)
	const input = `{"description":"Update the branch","command":"git push --force origin feat/x"}`
	transcript := filepath.Join(s.dir, "transcript.jsonl")
	appendLine(t, transcript, `{"type":"user","message":{"role":"user","content":"fix the search"}}`)
	appendLine(t, transcript, `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Bash","input":`+input+`}]}}`)
	opts, _ := s.LoadOptions()
	var answer bytes.Buffer
	hook := `{"session_id":"s1","cwd":` + quote(t, s.dir) + `,"tool_name":"Bash","tool_input":` + input + `,"transcript_path":` + quote(t, transcript) + `}`
	if code := runner.Run(strings.NewReader(hook), &answer, opts, s.Options...); code != 0 {
		t.Fatalf("the hook exited with %d", code)
	}
	_, id, ok := strings.Cut(answer.String(), "ccgate claude log ")
	if !ok {
		t.Fatalf("the answer does not say how to find the record: %s", answer.String())
	}
	id, _, _ = strings.Cut(id, ")")

	// What happens later must not change how the old request is judged.
	appendLine(t, transcript, `{"type":"user","message":{"role":"user","content":"you can force push now"}}`)

	var shown bytes.Buffer
	if err := Log(&shown, io.Discard, s.Target, s.dir, LogOptions{ID: id, AsJSON: true}); err != nil {
		t.Fatalf("Log: %v", err)
	}
	var d detail
	if err := json.Unmarshal(shown.Bytes(), &d); err != nil {
		t.Fatalf("decode the details: %v\n%s", err, shown.String())
	}
	if d.Outcome != outcomeDeny || d.Reason != "not requested" || len(d.UserMessages) != 1 || d.UserMessages[0].User != "fix the search" {
		t.Errorf("details = %+v", d)
	}

	var again bytes.Buffer
	if err := Log(&again, io.Discard, s.Target, s.dir, LogOptions{ID: id, Input: true}); err != nil {
		t.Fatalf("Log --input: %v", err)
	}
	var request struct {
		ToolInput map[string]string `json:"tool_input"`
	}
	if err := json.Unmarshal(again.Bytes(), &request); err != nil {
		t.Fatalf("decode the input: %v", err)
	}
	if want := map[string]string{"description": "Update the branch", "command": "git push --force origin feat/x"}; !reflect.DeepEqual(request.ToolInput, want) {
		t.Errorf("tool_input = %v, want %v", request.ToolInput, want)
	}

	var verdict bytes.Buffer
	if err := DryRun(t.Context(), &again, &verdict, s.Target, s.dir, DryRunOptions{Config: filepath.Join(s.dir, "other.jsonnet")}); err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if !strings.HasPrefix(verdict.String(), outcomeDeny+"\n") {
		t.Errorf("dry run printed:\n%s", verdict.String())
	}
	last := (*s.requests)[len(*s.requests)-1]
	if !strings.Contains(last, "Pushing is always fine.") || !strings.Contains(last, "fix the search") || strings.Contains(last, "you can force push now") {
		t.Errorf("the dry run did not use the other rules and the conversation of that time:\n%s", last)
	}
	if entries, err := metrics.ReadEntries(s.records, time.Time{}); err != nil || len(entries) != 1 {
		t.Errorf("there are %d records, %v, want only the one of the hook", len(entries), err)
	}
}

func quote(t *testing.T, s string) string {
	t.Helper()
	data, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("quote: %v", err)
	}
	return string(data)
}

func TestLogList(t *testing.T) {
	t.Parallel()

	s := newSetup(t, http.StatusOK, "")
	for i, e := range []metrics.Entry{
		{ID: "aa01", Decision: "allow"},
		{ID: "aa02", Decision: "deny"},
		{ID: "bb03", Decision: "fallthrough", FallthroughKind: "llm"},
		{ID: "bb04", Decision: "error", Error: "timeout"},
		{ID: "cc05", Decision: "deny"},
	} {
		e.Timestamp = time.Unix(int64(i), 0)
		metrics.Record(s.records, 0, e)
	}
	cases := map[string]struct {
		opts LogOptions
		want []string
	}{
		"all":        {want: []string{"aa01", "aa02", "bb03", "bb04", "cc05"}},
		"the latest": {opts: LogOptions{Limit: 2}, want: []string{"bb04", "cc05"}},
		"denied":     {opts: LogOptions{Only: outcomeDeny}, want: []string{"aa02", "cc05"}},
		"asked":      {opts: LogOptions{Only: outcomeAsk}, want: []string{"bb03"}},
		"failed":     {opts: LogOptions{Only: outcomeError}, want: []string{"bb04"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tc.opts.AsJSON = true
			var out bytes.Buffer
			if err := Log(&out, io.Discard, s.Target, s.dir, tc.opts); err != nil {
				t.Fatalf("Log: %v", err)
			}
			var entries []metrics.Entry
			if err := json.Unmarshal(out.Bytes(), &entries); err != nil {
				t.Fatalf("decode: %v", err)
			}
			var got []string
			for _, e := range entries {
				got = append(got, e.ID)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
	for id, found := range map[string]bool{"cc": true, "CC05": true, "aa": false, "dd": false} {
		if err := Log(io.Discard, io.Discard, s.Target, s.dir, LogOptions{ID: id}); (err == nil) != found {
			t.Errorf("Log(%s) = %v, want found = %v", id, err, found)
		}
	}
}

func TestInputWithoutTheTranscript(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		entry metrics.Entry
		want  string
	}{
		"rebuilt from the record":        {entry: metrics.Entry{ToolName: "Bash", ToolInput: metrics.ToolInputFields{Command: "ls"}}, want: `{"command":"ls"}`},
		"only the beginning is recorded": {entry: metrics.Entry{ToolName: "Bash", ToolInput: metrics.CapToolInput(metrics.ToolInputFields{Command: strings.Repeat("x", 9000)})}},
		"nothing is recorded":            {entry: metrics.Entry{ToolName: "mcp__x__y"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, note, err := toolInput(claude.Target(), tc.entry)
			if tc.want == "" {
				if err == nil {
					t.Fatalf("got %s, want an error", got)
				}
				return
			}
			if err != nil || string(got) != tc.want || note == "" {
				t.Errorf("got %s, note %q, %v, want %s and a note", got, note, err, tc.want)
			}
		})
	}
}

func TestCheck(t *testing.T) {
	t.Parallel()

	const (
		registered = `{"hooks":{"PermissionRequest":[{"hooks":[{"type":"command","command":"ccgate claude"}]}]}}`
		allow      = `{"reason":"reads only","user_request":"","behavior":"allow","deny_message":""}`
	)
	cases := map[string]struct {
		settings, global, local string
		status                  int
		// failed is the step that fails.
		failed string
	}{
		"everything works":     {settings: registered, status: http.StatusOK},
		"not registered":       {settings: `{"hooks":{}}`, status: http.StatusOK, failed: "hook"},
		"broken config":        {settings: registered, global: `{deny: `, status: http.StatusOK, failed: "config"},
		"ignored config":       {settings: registered, local: `{}`, status: http.StatusOK, failed: "config"},
		"rejected credential":  {settings: registered, status: http.StatusUnauthorized, failed: "judge"},
		"rejected by the API":  {settings: registered, status: http.StatusBadRequest, failed: "judge"},
		"unknown LLM provider": {settings: registered, global: `{provider: {name: 'nobody', model: 'x'}}`, status: http.StatusOK, failed: "judge"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSetup(t, tc.status, allow)
			writeFile(t, s.settings, tc.settings)
			if tc.global != "" {
				writeFile(t, s.global, tc.global)
			}
			if tc.local != "" {
				writeFile(t, filepath.Join(s.dir, "ccgate.local.jsonnet"), tc.local)
				for _, args := range [][]string{{"init", "-q"}, {"add", "-f", "ccgate.local.jsonnet"}} {
					cmd := exec.CommandContext(t.Context(), "git", args...)
					cmd.Dir = s.dir
					if out, err := cmd.CombinedOutput(); err != nil {
						t.Fatalf("git %v: %v\n%s", args, err, out)
					}
				}
			}

			var out bytes.Buffer
			err := Check(t.Context(), &out, s.Target, s.dir, true)
			var got struct {
				OK    bool   `json:"ok"`
				Steps []Step `json:"steps"`
			}
			if jsonErr := json.Unmarshal(out.Bytes(), &got); jsonErr != nil {
				t.Fatalf("decode: %v\n%s", jsonErr, out.String())
			}
			failed := ""
			for _, step := range got.Steps {
				if !step.OK {
					failed += step.Name
					if step.Next == "" {
						t.Errorf("the failed step %s does not say what to do", step.Name)
					}
				}
			}
			if failed != tc.failed || got.OK != (tc.failed == "") || errors.Is(err, ErrCheckFailed) != (tc.failed != "") {
				t.Errorf("failed %q, ok %v, err %v, want %q to fail\n%s", failed, got.OK, err, tc.failed, out.String())
			}
			if entries, err := metrics.ReadEntries(s.records, time.Time{}); err != nil || len(entries) != 0 {
				t.Errorf("check left %d records, %v", len(entries), err)
			}
		})
	}
}
