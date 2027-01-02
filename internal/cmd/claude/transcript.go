package claude

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	"github.com/tak848/ccgate/internal/prompt"
	"github.com/tak848/ccgate/internal/runner"
)

const transcriptReadBuffer = 1024 * 1024

// interruptMarkerPrefix starts the text block Claude Code writes as a
// user turn when the user interrupts a response or a tool call. It
// records that an interruption happened, not anything the user asked for.
const interruptMarkerPrefix = "[Request interrupted by user"

// harnessTags are the wrapper tags Claude Code puts around text it
// writes as a user turn: slash-command echoes, local command output, and
// background-task results, none of which the user typed. Only these
// known tags are dropped, so a real request that happens to start with
// markup such as <div> still reaches the classifier.
var harnessTags = []string{
	"<command-name>",
	"<command-message>",
	"<local-command-stdout>",
	"<local-command-stderr>",
	"<local-command-caveat>",
	"<bash-input>",
	"<bash-stdout>",
	"<bash-stderr>",
	"<task-notification>",
}

func hasHarnessTag(text string) bool {
	for _, tag := range harnessTags {
		if strings.HasPrefix(text, tag) {
			return true
		}
	}
	return false
}

// slashCommand matches the parts of a slash command that the user typed.
var slashCommand = regexp.MustCompile(`(?s)<command-name>(.*?)</command-name>(?:.*?<command-args>(.*?)</command-args>)?`)

const (
	toolAskUserQuestion = "AskUserQuestion"
	toolExitPlanMode    = "ExitPlanMode"
	mcpToolPrefix       = "mcp__"

	// Claude Code writes these as the result of a tool call.
	planApprovedPrefix = "User has approved your plan"
	rejectedPrefix     = "The user doesn't want to proceed with this tool use."
	rejectedFeedback   = "the user said:"
)

// originHuman is the origin.kind of a message the user typed. Messages
// from background tasks and from other agents have other kinds.
const originHuman = "human"

type origin struct {
	Kind string `json:"kind"`
}

// transcriptEntry is the part of a Claude Code transcript JSONL line
// the loader reads. Tool calls are tool_use blocks inside assistant
// lines. User lines carry either a plain string or an array of blocks:
// tool_result blocks, plus a text block when the user typed feedback
// while answering a permission prompt. A message the user typed while
// Claude was working is an attachment line.
type transcriptEntry struct {
	Type string `json:"type"`
	// IsMeta marks lines Claude Code generated itself (skill bodies,
	// slash-command expansions, local-command caveats).
	IsMeta bool `json:"isMeta"`
	// IsSidechain marks subagent lines, whose user turns are prompts
	// written by the parent agent rather than by the user.
	IsSidechain bool `json:"isSidechain"`
	// IsCompactSummary marks the summary of an earlier part of the
	// conversation. Claude wrote it, though it is stored as a user turn.
	IsCompactSummary bool    `json:"isCompactSummary"`
	Origin           *origin `json:"origin"`
	Message          struct {
		Content jsontext.Value `json:"content"`
	} `json:"message"`
	Attachment struct {
		Type   string         `json:"type"`
		Prompt jsontext.Value `json:"prompt"`
		Origin *origin        `json:"origin"`
	} `json:"attachment"`
}

type contentBlock struct {
	Type string `json:"type"`
	// text
	Text string `json:"text"`
	// tool_use
	ID    string         `json:"id"`
	Name  string         `json:"name"`
	Input jsontext.Value `json:"input"`
	// tool_result
	ToolUseID string         `json:"tool_use_id"`
	IsError   bool           `json:"is_error"`
	Content   jsontext.Value `json:"content"`
}

// loadConversation reads what the user said and which tools Claude
// called from the whole transcript. An approval can be far from the end,
// because tool results make up most of a transcript. size is the number of
// bytes to read, or 0 for all.
func loadConversation(path string, size int64) ([]prompt.ConversationEntry, error) {
	if path == "" {
		return nil, nil
	}
	p := transcriptParser{calls: map[string]prompt.ConversationEntry{}}
	err := readLines(path, size, func(line []byte, _ int64) { p.add(line) })
	return p.entries, err
}

// toolCalls lists the calls of the tool in the whole transcript.
func toolCalls(path, tool string) ([]runner.ToolCall, error) {
	var calls []runner.ToolCall
	err := readLines(path, 0, func(line []byte, end int64) {
		var e transcriptEntry
		if err := unmarshal(line, &e); err != nil || e.Type != "assistant" {
			return
		}
		_, blocks := parseContent(e.Message.Content)
		for _, b := range blocks {
			if b.Type == "tool_use" && b.Name == tool {
				calls = append(calls, runner.ToolCall{Input: bytes.Clone(b.Input), End: end})
			}
		}
	})
	return calls, err
}

// readLines calls add with each line and the position after it. The line is
// valid during the call. size is the number of bytes to read, or 0 for all.
func readLines(path string, size int64, add func(line []byte, end int64)) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open transcript: %w", err)
	}
	defer func() { _ = f.Close() }()

	var source io.Reader = f
	if size > 0 {
		source = io.LimitReader(f, size)
	}
	r := bufio.NewReaderSize(source, transcriptReadBuffer)
	var end int64
	for {
		line, err := readLine(r)
		end += int64(len(line))
		add(line, end)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read transcript: %w", err)
		}
	}
}

// readLine returns the next line. It is valid until the next call.
func readLine(r *bufio.Reader) ([]byte, error) {
	line, err := r.ReadSlice('\n')
	if !errors.Is(err, bufio.ErrBufferFull) {
		return line, err
	}
	long := bytes.Clone(line)
	rest, err := r.ReadBytes('\n')
	return append(long, rest...), err
}

type transcriptParser struct {
	entries []prompt.ConversationEntry
	// calls holds the tool calls by ID, to tell which tool a result is from.
	calls map[string]prompt.ConversationEntry
}

// add reads one JSONL line. Lines of an unknown shape are skipped: the
// transcript is best-effort context.
func (p *transcriptParser) add(line []byte) {
	var e transcriptEntry
	if err := unmarshal(line, &e); err != nil || e.IsMeta || e.IsSidechain || e.IsCompactSummary {
		return
	}
	// Dispatch on the line type, not message.role: other line types
	// (e.g. api-request-blob, a copy of an API request) also carry a
	// message with a role, and would duplicate or invent turns.
	switch e.Type {
	case "user":
		_, blocks := parseContent(e.Message.Content)
		for _, b := range blocks {
			if b.Type == "tool_result" {
				p.addResult(b)
			}
		}
		p.addUserText(contentText(e.Message.Content), e.Origin)
	case "attachment":
		if e.Attachment.Type == "queued_command" && e.Attachment.Origin != nil {
			p.addUserText(contentText(e.Attachment.Prompt), e.Attachment.Origin)
		}
	case "assistant":
		_, blocks := parseContent(e.Message.Content)
		for _, b := range blocks {
			if b.Type == "tool_use" && b.Name != "" {
				p.addCall(b)
			}
		}
	}
}

func (p *transcriptParser) addCall(b contentBlock) {
	call := prompt.ConversationEntry{Tool: b.Name, Input: toolInput(b.Input)}
	p.calls[b.ID] = call
	// The answer repeats the question, and the approval repeats the plan.
	if b.Name != toolAskUserQuestion && b.Name != toolExitPlanMode {
		p.entries = append(p.entries, call)
	}
}

// addResult keeps the results in which Claude Code reports what the user
// decided. The text alone does not show that, because a command or an MCP
// server can print the same words. It has to answer a call whose result
// is written by Claude Code.
func (p *transcriptParser) addResult(b contentBlock) {
	call, ok := p.calls[b.ToolUseID]
	if !ok {
		return
	}
	text := contentText(b.Content)
	switch {
	case b.IsError:
		if strings.HasPrefix(text, rejectedPrefix) && !strings.HasPrefix(call.Tool, mcpToolPrefix) {
			_, said, _ := strings.Cut(text, rejectedFeedback)
			p.entries = append(p.entries, prompt.ConversationEntry{UserRejected: call.Tool, Input: call.Input, UserSaid: strings.TrimSpace(said)})
		}
	case call.Tool == toolAskUserQuestion:
		p.entries = append(p.entries, prompt.ConversationEntry{UserAnswer: text})
	case call.Tool == toolExitPlanMode && strings.HasPrefix(text, planApprovedPrefix):
		p.entries = append(p.entries, prompt.ConversationEntry{UserApprovedPlan: text})
	}
}

// addUserText keeps the text if the user typed it. Lines without an
// origin are judged by their text.
func (p *transcriptParser) addUserText(text string, from *origin) {
	text = strings.TrimSpace(text)
	if from != nil && from.Kind != originHuman {
		return
	}
	if from != nil {
		if m := slashCommand.FindStringSubmatch(text); m != nil && hasHarnessTag(text) {
			text = strings.TrimSpace(m[1] + " " + m[2])
		}
	}
	if text == "" || strings.HasPrefix(text, interruptMarkerPrefix) || hasHarnessTag(text) {
		return
	}
	p.entries = append(p.entries, prompt.ConversationEntry{User: text})
}

// toolInput returns what identifies the call: the command or the file for
// the tools that have one, and the whole input for the others.
func toolInput(raw jsontext.Value) string {
	var known struct {
		Command  string `json:"command"`
		FilePath string `json:"file_path"`
	}
	if err := unmarshal(raw, &known); err != nil {
		return string(raw)
	}
	return cmp.Or(known.Command, known.FilePath, string(raw))
}

// contentText returns the plain string or the text blocks of a content.
func contentText(raw jsontext.Value) string {
	text, blocks := parseContent(raw)
	if text != "" {
		return text
	}
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// parseContent decodes a content, which is either a plain string or an
// array of content blocks. Any other shape yields nothing.
func parseContent(raw jsontext.Value) (string, []contentBlock) {
	switch raw.Kind() {
	case '"':
		var s string
		if err := unmarshal(raw, &s); err != nil {
			return "", nil
		}
		return s, nil
	case '[':
		var blocks []contentBlock
		if err := unmarshal(raw, &blocks); err != nil {
			return "", nil
		}
		return "", blocks
	}
	return "", nil
}

func unmarshal(data []byte, v any) error {
	return json.Unmarshal(data, v, jsontext.AllowInvalidUTF8(true), jsontext.AllowDuplicateNames(true))
}
