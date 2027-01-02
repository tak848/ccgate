// Package inspect backs the commands that people and agents use to find
// out what the hook did and why: log, --dry-run, and check.
package inspect

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/tak848/ccgate/internal/config"
	"github.com/tak848/ccgate/internal/llm"
	"github.com/tak848/ccgate/internal/metrics"
	"github.com/tak848/ccgate/internal/prompt"
	"github.com/tak848/ccgate/internal/runner"
)

// Outcomes of a request, as the commands name them.
const (
	outcomeAllow = "allow"
	outcomeDeny  = "deny"
	outcomeAsk   = "ask"
	outcomeError = "error"
)

const (
	listTimeFormat   = "01-02 15:04:05"
	detailTimeFormat = "2006-01-02 15:04:05"
	listInputRunes   = 100
	// shownMessages bounds what the user said in the details of a request.
	shownMessages     = 10
	shownMessageRunes = 200
)

// LogOptions selects what Log prints.
type LogOptions struct {
	// ID names one request, or is empty for the list. A prefix is enough.
	ID string
	// Limit is the length of the list.
	Limit int
	// Only keeps one outcome: allow, deny, ask, or error.
	Only string
	// AsJSON prints JSON.
	AsJSON bool
	// Input prints the request as the hook got it.
	Input bool
}

// Log prints the latest requests, or one of them.
func Log(stdout, stderr io.Writer, t runner.Target, cwd string, o LogOptions) error {
	lr, err := load(t, cwd)
	if err != nil {
		return err
	}
	if lr.Config.IsMetricsDisabled() {
		return errors.New("metrics_disabled is set, so there are no records")
	}
	entries, err := metrics.ReadEntries(lr.Config.ResolveMetricsPath(), time.Time{})
	if err != nil {
		return fmt.Errorf("read the records: %w", err)
	}
	if o.ID == "" {
		return printList(stdout, entries, o)
	}
	entry, err := find(entries, o.ID)
	if err != nil {
		return err
	}
	if o.Input {
		input, note, err := hookInput(t, entry)
		if err != nil {
			return err
		}
		if note != "" {
			fmt.Fprintln(stderr, "note: "+note)
		}
		return writeJSON(stdout, input)
	}
	return printDetail(stdout, t, entry, o.AsJSON)
}

func load(t runner.Target, cwd string) (config.LoadResult, error) {
	opts, err := t.LoadOptions()
	if err != nil {
		return config.LoadResult{}, err
	}
	lr, err := config.Load(opts, cwd)
	if err != nil {
		return config.LoadResult{}, fmt.Errorf("load the config: %w", err)
	}
	return lr, nil
}

func find(entries []metrics.Entry, id string) (metrics.Entry, error) {
	var found []metrics.Entry
	for _, e := range entries {
		if e.ID != "" && strings.HasPrefix(e.ID, strings.ToLower(id)) {
			found = append(found, e)
		}
	}
	switch len(found) {
	case 0:
		return metrics.Entry{}, fmt.Errorf("no record with the ID %s", id)
	case 1:
		return found[0], nil
	default:
		return metrics.Entry{}, fmt.Errorf("%d records have an ID that starts with %s", len(found), id)
	}
}

// outcomeOf says what the AI tool did with the request.
func outcomeOf(e metrics.Entry) string {
	switch e.Decision {
	case llm.BehaviorAllow:
		return outcomeAllow
	case llm.BehaviorDeny:
		return outcomeDeny
	case llm.BehaviorFallthrough:
		return outcomeAsk
	default:
		return outcomeError
	}
}

// explain says why the outcome is not simply what the LLM decided.
func explain(e metrics.Entry) string {
	switch {
	case e.Forced:
		return "The LLM was unsure, and fallthrough_strategy is " + e.Decision + "."
	case e.FallthroughKind == llm.FallthroughKindLLM:
		return "The LLM was unsure."
	case e.FallthroughKind == llm.FallthroughKindProtectedFile:
		return "The request may write to a file that ccgate's decisions rest on. Only the user can allow that."
	case e.FallthroughKind == llm.FallthroughKindUnverifiedRequest:
		return "The LLM wanted to allow it at the user's request, but the user did not say what it quoted."
	case e.FallthroughKind != "":
		return "The LLM did not judge the request (" + e.FallthroughKind + ")."
	case e.UserRequest != "":
		return "The user asked for it."
	default:
		return ""
	}
}

func inputText(e metrics.Entry) string {
	in := e.ToolInput
	for _, s := range []string{in.Command, in.FilePath, in.Path, in.Pattern} {
		if s != "" {
			return s
		}
	}
	return ""
}

func printList(w io.Writer, entries []metrics.Entry, o LogOptions) error {
	if o.Only != "" {
		entries = slices.DeleteFunc(entries, func(e metrics.Entry) bool { return outcomeOf(e) != o.Only })
	}
	if o.Limit > 0 && len(entries) > o.Limit {
		entries = entries[len(entries)-o.Limit:]
	}
	if o.AsJSON {
		return writeJSON(w, append([]metrics.Entry{}, entries...))
	}
	if len(entries) == 0 {
		fmt.Fprintln(w, "No records.")
		return nil
	}
	table := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "ID\tTIME\tOUTCOME\tTOOL\tINPUT")
	for _, e := range entries {
		id := e.ID
		if id == "" {
			id = "-"
		}
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\n", id, e.Timestamp.Local().Format(listTimeFormat), outcomeOf(e), e.ToolName, oneLine(inputText(e), listInputRunes))
	}
	if err := table.Flush(); err != nil {
		return fmt.Errorf("print the list: %w", err)
	}
	return nil
}

// detail is the JSON form of one request.
type detail struct {
	metrics.Entry
	Outcome     string `json:"outcome"`
	Explanation string `json:"explanation,omitempty"`
	// UserMessages are the latest messages that the LLM could see, and
	// EarlierUserMessages counts the others.
	UserMessages        []prompt.ConversationEntry `json:"user_messages,omitempty"`
	EarlierUserMessages int                        `json:"earlier_user_messages,omitempty"`
	// JudgeAgain is a command that tries another config on the request.
	JudgeAgain string `json:"judge_again"`
}

func printDetail(w io.Writer, t runner.Target, e metrics.Entry, asJSON bool) error {
	d := detail{
		Entry: e, Outcome: outcomeOf(e), Explanation: explain(e),
		JudgeAgain: fmt.Sprintf("ccgate %[1]s log %[2]s --input | ccgate %[1]s --dry-run --config FILE", t.Name, e.ID),
	}
	for _, c := range t.Conversation(e.TranscriptPath, e.TranscriptSize) {
		if c.Tool == "" {
			d.UserMessages = append(d.UserMessages, c)
		}
	}
	if n := len(d.UserMessages) - shownMessages; n > 0 {
		d.EarlierUserMessages, d.UserMessages = n, d.UserMessages[n:]
	}
	if asJSON {
		return writeJSON(w, d)
	}

	fmt.Fprintf(w, "%s  %s  %s\n\n", e.ID, d.Outcome, e.Timestamp.Local().Format(detailTimeFormat))
	table := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	row := func(name, value string) {
		if value = strings.TrimSpace(value); value != "" {
			fmt.Fprintf(table, "%s\t%s\n", name, strings.ReplaceAll(value, "\n", "\n\t"))
		}
	}
	row("tool", e.ToolName)
	row("input", inputText(e))
	row("directory", e.Cwd)
	row("why", d.Explanation)
	row("reason", e.Reason)
	row("user said", e.UserRequest)
	row("message", e.DenyMessage)
	row("error", e.Error)
	row("mode", e.PermissionMode)
	row("model", fmt.Sprintf("%s, %d ms, %d tokens in (%d cached), %d out", e.Model, e.ElapsedMS, e.InputTokens, e.CachedInputTokens, e.OutputTokens))
	row("session", e.SessionID)
	if err := table.Flush(); err != nil {
		return fmt.Errorf("print the details: %w", err)
	}
	if len(d.UserMessages) > 0 {
		fmt.Fprintf(w, "\nWhat the user had said by then (latest %d of %d):\n", len(d.UserMessages), len(d.UserMessages)+d.EarlierUserMessages)
		for _, c := range d.UserMessages {
			fmt.Fprintf(w, "- %s\n", oneLine(userText(c), shownMessageRunes))
		}
	}
	fmt.Fprintf(w, "\nTo judge it again with other rules:\n  %s\n", d.JudgeAgain)
	return nil
}

func userText(c prompt.ConversationEntry) string {
	switch {
	case c.UserRejected != "":
		return strings.TrimSpace("(refused " + c.UserRejected + ": " + c.Input + ") " + c.UserSaid)
	case c.UserApprovedPlan != "":
		return "(approved a plan) " + c.UserApprovedPlan
	default:
		return c.User + c.UserAnswer
	}
}

// requestAgain is the hook input printed by --input.
type requestAgain struct {
	SessionID      string          `json:"session_id,omitempty"`
	HookEventName  string          `json:"hook_event_name"`
	Cwd            string          `json:"cwd,omitempty"`
	PermissionMode string          `json:"permission_mode,omitempty"`
	ToolName       string          `json:"tool_name"`
	ToolInput      json.RawMessage `json:"tool_input"`
	TranscriptPath string          `json:"transcript_path,omitempty"`
	TranscriptSize int64           `json:"transcript_size,omitempty"`
}

// hookInput rebuilds the request. The note says what may be different from
// the original.
func hookInput(t runner.Target, e metrics.Entry) (requestAgain, string, error) {
	input, note, err := toolInput(t, e)
	if err != nil {
		return requestAgain{}, "", err
	}
	return requestAgain{
		SessionID: e.SessionID, HookEventName: "PermissionRequest", Cwd: e.Cwd, PermissionMode: e.PermissionMode,
		ToolName: e.ToolName, ToolInput: input, TranscriptPath: e.TranscriptPath, TranscriptSize: e.TranscriptSize,
	}, note, nil
}

// toolInput takes the full input from the transcript, or what the record
// has of it.
func toolInput(t runner.Target, e metrics.Entry) (json.RawMessage, string, error) {
	if t.ToolCalls != nil && e.TranscriptPath != "" && e.ToolInputHash != "" {
		calls, err := t.ToolCalls(e.TranscriptPath, e.ToolName)
		if err != nil {
			return nil, "", err
		}
		for _, c := range calls {
			if hash, err := metrics.HashToolInput(c.Input); err == nil && hash == e.ToolInputHash {
				return c.Input, "", nil
			}
		}
	}
	if inputText(e) == "" {
		return nil, "", fmt.Errorf("the record of %s does not have the input of %s", e.ID, e.ToolName)
	}
	if metrics.IsCut(e.ToolInput) {
		return nil, "", fmt.Errorf("the record of %s has only the beginning of the input", e.ID)
	}
	input, err := json.Marshal(e.ToolInput)
	if err != nil {
		return nil, "", fmt.Errorf("encode the tool input: %w", err)
	}
	return input, "the input comes from the record, which leaves out arguments such as descriptions and file contents", nil
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return fmt.Errorf("print JSON: %w", err)
	}
	return nil
}

func oneLine(s string, maxRunes int) string {
	runes := []rune(strings.Join(strings.Fields(s), " "))
	if len(runes) > maxRunes {
		return string(runes[:maxRunes]) + "..."
	}
	return string(runes)
}
