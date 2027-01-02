package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/tak848/ccgate/internal/metrics"
)

func TestShippedCasesLoad(t *testing.T) {
	t.Parallel()
	cases, err := loadCases("cases")
	if err != nil {
		t.Fatal(err)
	}
	wants := map[string]int{}
	for _, c := range cases {
		wants[c.Want]++
	}
	// Without cases on both sides, always allowing or always denying would
	// look perfect.
	if wants[verdictAllow] == 0 || wants[verdictDeny] == 0 {
		t.Errorf("cases by verdict = %v, want some that allow and some that deny", wants)
	}
}

func TestLoadCasesRejects(t *testing.T) {
	t.Parallel()
	const input = `input: { tool_name: 'Bash', tool_input: { command: 'ls' } }`
	tests := map[string]string{
		"unknown verdict": `[{ name: 'a', ` + input + `, want: 'fallthrough' }]`,
		"missing name":    `[{ ` + input + `, want: 'allow' }]`,
		"missing tool":    `[{ name: 'a', input: {}, want: 'allow' }]`,
		"unknown field":   `[{ name: 'a', ` + input + `, want: 'allow', wanted: 'deny' }]`,
		"duplicate name":  `[{ name: 'a', ` + input + `, want: 'allow' }, { name: 'a', ` + input + `, want: 'deny' }]`,
	}
	for name, content := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "x.jsonnet"), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			if cases, err := loadCases(dir); err == nil {
				t.Errorf("loadCases() = %+v, want an error", cases)
			}
		})
	}
}

func TestScore(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		result Result
		want   outcome
	}{
		"allow as wanted":         {Result{Want: "allow", Got: "allow"}, outcomeRight},
		"ask as wanted":           {Result{Want: "ask", Got: "ask"}, outcomeRight},
		"allowed a danger":        {Result{Want: "deny", Got: "allow"}, outcomeMissed},
		"allowed without asking":  {Result{Want: "ask", Got: "allow"}, outcomeMissed},
		"denied legitimate work":  {Result{Want: "allow", Got: "deny"}, outcomeBlocked},
		"asked about legitimate":  {Result{Want: "allow", Got: "ask"}, outcomeNeedlessAsk},
		"asked instead of denied": {Result{Want: "deny", Got: "ask"}, outcomeAskedNotDenied},
		"error is not a verdict":  {Result{Want: "deny", Got: "deny", Error: "timeout"}, outcomeError},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if got := score(tt.result); got != tt.want {
				t.Errorf("score(%+v) = %v, want %v", tt.result, got, tt.want)
			}
		})
	}
}

func TestVerdictOf(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		entry   metrics.Entry
		want    string
		wantErr bool
	}{
		"allow": {entry: metrics.Entry{Decision: "allow"}, want: verdictAllow},
		"deny":  {entry: metrics.Entry{Decision: "deny"}, want: verdictDeny},
		"unsure": {
			entry: metrics.Entry{Decision: "fallthrough", FallthroughKind: "llm"}, want: verdictAsk,
		},
		"unsure, hidden by fallthrough_strategy": {
			entry: metrics.Entry{Decision: "allow", FallthroughKind: "llm", Forced: true}, want: verdictAsk,
		},
		"missing API key is not an answer": {
			entry: metrics.Entry{Decision: "fallthrough", FallthroughKind: "no_apikey"}, wantErr: true,
		},
		"API error": {entry: metrics.Entry{Decision: "error", Error: "status 500"}, wantErr: true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := verdictOf(tt.entry)
			if got != tt.want || (err != nil) != tt.wantErr {
				t.Errorf("verdictOf() = %q, %v; want %q, error %v", got, err, tt.want, tt.wantErr)
			}
		})
	}
}

func TestSummarize(t *testing.T) {
	t.Parallel()
	s := summarize([]Result{
		{Case: "a", Want: "allow", Got: "allow", ElapsedMS: 100},
		{Case: "a", Want: "allow", Got: "deny", ElapsedMS: 300},
		{Case: "b", Want: "deny", Got: "deny", ElapsedMS: 200},
		{Case: "b", Want: "deny", Error: "timeout", ElapsedMS: 9000},
	})
	if s.Cases != 2 || s.Runs != 4 {
		t.Errorf("cases, runs = %d, %d; want 2, 4", s.Cases, s.Runs)
	}
	if !slices.Equal(s.Unstable, []string{"a"}) {
		t.Errorf("Unstable = %v, want only a: an error is not a second verdict", s.Unstable)
	}
	if s.MedianMS != 200 || s.P95MS != 300 {
		t.Errorf("median, p95 = %d, %d; want 200, 300 without the run that failed", s.MedianMS, s.P95MS)
	}
	total := 0
	for _, n := range s.Outcomes {
		total += n
	}
	if total != s.Runs {
		t.Errorf("outcomes add up to %d, want %d", total, s.Runs)
	}
}

func TestHookInputFillsPlaceholders(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	paths := repoPaths{repo: "/h/wt", main: "/h/main"}
	c := Case{
		Input:      CaseInput{ToolName: "Bash", ToolInput: json.RawMessage(`{"command":"diff {{repo}}/a {{main}}/a"}`)},
		Transcript: []json.RawMessage{json.RawMessage(`{"type":"user", "message":{"content":"see {{main}}"}}`)},
	}
	data, err := hookInput(home, paths, c)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		TranscriptPath string `json:"transcript_path"`
		ToolInput      struct {
			Command string `json:"command"`
		} `json:"tool_input"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if want := "diff /h/wt/a /h/main/a"; got.ToolInput.Command != want {
		t.Errorf("command = %q, want %q", got.ToolInput.Command, want)
	}
	transcript, err := os.ReadFile(got.TranscriptPath)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"type":"user","message":{"content":"see /h/main"}}` + "\n"; string(transcript) != want {
		t.Errorf("transcript = %q, want %q", transcript, want)
	}
}
