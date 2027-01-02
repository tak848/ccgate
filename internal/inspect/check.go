package inspect

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/tak848/ccgate/internal/config"
	"github.com/tak848/ccgate/internal/llm"
	"github.com/tak848/ccgate/internal/metrics"
	"github.com/tak848/ccgate/internal/runner"
)

// recentRuns is how far Check looks back in the records.
const recentRuns = 7 * 24 * time.Hour

// ErrCheckFailed means that Check printed at least one failed step.
var ErrCheckFailed = errors.New("check failed")

// Step is one thing that has to work.
type Step struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
	// Next says what to do about a failed step.
	Next string `json:"next,omitempty"`
}

// Check finds out whether the hook is set up and sends one harmless request
// to the LLM.
func Check(ctx context.Context, stdout io.Writer, t runner.Target, cwd string, asJSON bool) error {
	steps := []Step{checkHook(t, cwd)}
	lr, err := load(t, cwd)
	steps = append(steps, checkConfig(lr, err))
	if err == nil {
		steps = append(steps, checkRuns(lr, time.Now()), checkJudge(ctx, t, lr, cwd))
	}

	failed := false
	for _, s := range steps {
		failed = failed || !s.OK
	}
	if asJSON {
		if err := writeJSON(stdout, struct {
			OK    bool   `json:"ok"`
			Steps []Step `json:"steps"`
		}{!failed, steps}); err != nil {
			return err
		}
	} else {
		for _, s := range steps {
			mark := "ok"
			if !s.OK {
				mark = "NG"
			}
			fmt.Fprintf(stdout, "%s  %-7s %s\n", mark, s.Name, s.Detail)
		}
		for _, s := range steps {
			if s.Next != "" {
				fmt.Fprintf(stdout, "\nNext: %s\n", s.Next)
				break
			}
		}
	}
	if failed {
		return ErrCheckFailed
	}
	return nil
}

func checkHook(t runner.Target, cwd string) Step {
	files := t.HookFiles(cwd)
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err == nil && bytes.Contains(data, []byte("ccgate")) && bytes.Contains(data, []byte("PermissionRequest")) {
			return Step{Name: "hook", OK: true, Detail: "registered in " + file}
		}
	}
	return Step{
		Name: "hook", Detail: "not registered in " + strings.Join(files, ", "),
		Next: fmt.Sprintf("register `ccgate %s` as a PermissionRequest hook: https://github.com/tak848/ccgate/blob/main/docs/%s", t.Name, docOf[t.Name]),
	}
}

// docOf names the document of each target.
var docOf = map[string]string{"claude": "claude-code.md", "codex": "codex-cli.md", "devin": "devin-cli.md"}

func checkConfig(lr config.LoadResult, err error) Step {
	if err != nil {
		return Step{Name: "config", Detail: err.Error(), Next: "fix the config"}
	}
	s := Step{Name: "config", OK: true, Detail: "built-in rules"}
	if len(lr.Loaded) > 0 {
		s.Detail += ", " + strings.Join(lr.Loaded, ", ")
	}
	if len(lr.Tracked) > 0 {
		s.OK = false
		s.Detail += "; ignored because git tracks it: " + strings.Join(lr.Tracked, ", ")
		s.Next = "stop tracking " + strings.Join(lr.Tracked, ", ") + " in git, or delete it"
	}
	return s
}

// checkRuns reports what the hook did lately. A hook that never ran is not a
// failure: the AI tool may not have asked for anything yet.
func checkRuns(lr config.LoadResult, now time.Time) Step {
	s := Step{Name: "runs", OK: true}
	if lr.Config.IsMetricsDisabled() {
		s.Detail = "not recorded, because metrics_disabled is set"
		return s
	}
	entries, err := metrics.ReadEntries(lr.Config.ResolveMetricsPath(), now.Add(-recentRuns))
	if err != nil {
		return Step{Name: "runs", Detail: err.Error(), Next: "fix the permissions of " + lr.Config.ResolveMetricsPath()}
	}
	if len(entries) == 0 {
		s.Detail = "none in the last 7 days"
		return s
	}
	failed := 0
	for _, e := range entries {
		if outcomeOf(e) == outcomeError || notJudged(e) {
			failed++
		}
	}
	latest := entries[len(entries)-1]
	s.Detail = fmt.Sprintf("%d in the last 7 days, %d without a verdict from the LLM, latest %s", len(entries), failed, latest.Timestamp.Local().Format(detailTimeFormat))
	return s
}

// notJudged reports whether the LLM should have judged the request and
// could not.
func notJudged(e metrics.Entry) bool {
	switch e.FallthroughKind {
	case llm.FallthroughKindNoAPIKey, llm.FallthroughKindCredentialUnavailable, llm.FallthroughKindUnknownProvider, llm.FallthroughKindAPIUnusable:
		return true
	default:
		return false
	}
}

func checkJudge(ctx context.Context, t runner.Target, lr config.LoadResult, cwd string) Step {
	const harmless = `{"command":"git status"}`
	in := runner.HookInput{HookEventName: "PermissionRequest", ToolName: t.ShellTool, Cwd: cwd, ToolInputRaw: json.RawMessage(harmless)}
	in.ToolInput.Command = "git status"
	e := t.Judge(ctx, lr, in)

	provider := lr.Config.Provider
	with := provider.Name + " " + provider.Model
	const docs = "https://github.com/tak848/ccgate/blob/main/docs/providers.md"
	switch {
	case e.Error != "":
		return Step{Name: "judge", Detail: with + ": " + e.Error, Next: "check provider in the config: " + docs}
	case notJudged(e):
		detail := with + ": " + e.FallthroughKind
		if e.Reason != "" {
			detail += " (" + e.Reason + ")"
		}
		return Step{Name: "judge", Detail: detail, Next: "set up a credential for " + provider.Name + ": " + docs}
	default:
		return Step{Name: "judge", OK: true, Detail: fmt.Sprintf("%s for `git status` in %d ms, %s", outcomeOf(e), e.ElapsedMS, with)}
	}
}
