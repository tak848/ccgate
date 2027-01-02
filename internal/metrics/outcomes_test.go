package metrics

import (
	"maps"
	"path/filepath"
	"testing"
	"time"
)

func TestBuildReportOutcomes(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		entries []Entry
		want    Outcomes
	}{
		"unsure requests stay visible whatever fallthrough_strategy did": {
			entries: []Entry{
				{Decision: "allow", FallthroughKind: "llm", Forced: true},
				{Decision: "allow", FallthroughKind: "llm", Forced: true},
				{Decision: "deny", FallthroughKind: "llm", Forced: true},
				{Decision: "fallthrough", FallthroughKind: "llm"},
			},
			want: Outcomes{
				Total:  4,
				Unsure: UnsureOutcomes{Total: 4, AutoAllowed: 2, AutoDenied: 1, PassedUpstream: 1},
			},
		},
		"clear verdicts": {
			entries: []Entry{{Decision: "allow"}, {Decision: "allow"}, {Decision: "deny"}},
			want:    Outcomes{Total: 3, LLMAllow: 2, LLMDeny: 1},
		},
		"requests without a verdict are grouped by kind": {
			entries: []Entry{
				{Decision: "fallthrough", FallthroughKind: "no_apikey"},
				{Decision: "fallthrough", FallthroughKind: "credential_unavailable"},
				{Decision: "fallthrough", FallthroughKind: "credential_unavailable"},
				{Decision: "fallthrough"},
			},
			want: Outcomes{
				Total:           4,
				NotJudged:       4,
				NotJudgedByKind: map[string]int{"no_apikey": 1, "credential_unavailable": 2, unknownKind: 1},
			},
		},
		"errors": {
			entries: []Entry{{Decision: "error", Error: "timeout"}, {Decision: "allow"}},
			want:    Outcomes{Total: 2, LLMAllow: 1, Errors: 1},
		},
		"user interaction tools are not counted": {
			entries: []Entry{{Decision: "fallthrough", FallthroughKind: "user_interaction"}, {Decision: "allow"}},
			want:    Outcomes{Total: 1, LLMAllow: 1},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "metrics.jsonl")
			for i := range tt.entries {
				tt.entries[i].Timestamp = time.Now()
				tt.entries[i].ToolName = "Bash"
			}
			writeEntries(t, path, tt.entries)

			report, err := buildReport([]string{path}, ReportOptions{Days: 1})
			if err != nil {
				t.Fatal(err)
			}
			got := report.Outcomes
			if !maps.Equal(got.NotJudgedByKind, tt.want.NotJudgedByKind) {
				t.Errorf("NotJudgedByKind = %v, want %v", got.NotJudgedByKind, tt.want.NotJudgedByKind)
			}
			got.NotJudgedByKind, tt.want.NotJudgedByKind = nil, nil
			if got.Total != tt.want.Total || got.LLMAllow != tt.want.LLMAllow || got.LLMDeny != tt.want.LLMDeny ||
				got.Unsure != tt.want.Unsure || got.NotJudged != tt.want.NotJudged || got.Errors != tt.want.Errors {
				t.Errorf("Outcomes = %+v, want %+v", got, tt.want)
			}
			if sum := got.LLMAllow + got.LLMDeny + got.Unsure.Total + got.NotJudged + got.Errors; sum != got.Total {
				t.Errorf("groups add up to %d, want Total %d", sum, got.Total)
			}
		})
	}
}

func TestBuildReportTopRowsSplitForcedDecisions(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "metrics.jsonl")
	input := ToolInputFields{Command: "gh pr merge 1"}
	now := time.Now()
	writeEntries(t, path, []Entry{
		{Timestamp: now, ToolName: "Bash", Decision: "allow", FallthroughKind: "llm", Forced: true, ToolInput: input},
		{Timestamp: now, ToolName: "Bash", Decision: "allow", FallthroughKind: "llm", Forced: true, ToolInput: input},
		{Timestamp: now, ToolName: "Bash", Decision: "fallthrough", FallthroughKind: "llm", ToolInput: input},
	})

	report, err := buildReport([]string{path}, ReportOptions{Days: 1, DetailsTop: 1})
	if err != nil {
		t.Fatal(err)
	}
	want := ToolInputSummary{ToolName: "Bash", ToolInput: input, Count: 3, ForcedAllow: 2}
	if len(report.FallthroughTop) != 1 || report.FallthroughTop[0] != want {
		t.Errorf("FallthroughTop = %+v, want [%+v]", report.FallthroughTop, want)
	}
}

func TestBuildReportPossiblyIncomplete(t *testing.T) {
	t.Parallel()

	const days = 7
	inPeriod := Entry{Timestamp: time.Now().AddDate(0, 0, -2), ToolName: "Bash", Decision: "allow"}
	beforePeriod := Entry{Timestamp: time.Now().AddDate(0, 0, -days-3), ToolName: "Bash", Decision: "allow"}

	tests := map[string]struct {
		rotated []Entry
		current []Entry
		want    bool
	}{
		"never rotated, no use on the first days": {
			current: []Entry{inPeriod},
			want:    false,
		},
		"rotated, and the period starts after the oldest entry": {
			rotated: []Entry{beforePeriod, inPeriod},
			current: []Entry{inPeriod},
			want:    false,
		},
		"rotated, and nothing older than the period is left": {
			rotated: []Entry{inPeriod},
			current: []Entry{inPeriod},
			want:    true,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "metrics.jsonl")
			if tt.rotated != nil {
				writeEntries(t, path+".1", tt.rotated)
			}
			writeEntries(t, path, tt.current)

			report, err := buildReport([]string{path}, ReportOptions{Days: days})
			if err != nil {
				t.Fatal(err)
			}
			if report.PossiblyIncomplete != tt.want {
				t.Errorf("PossiblyIncomplete = %v, want %v", report.PossiblyIncomplete, tt.want)
			}
		})
	}
}
