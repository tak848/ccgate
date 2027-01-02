package runner

import (
	"context"
	"encoding/json"

	"github.com/tak848/ccgate/internal/config"
	"github.com/tak848/ccgate/internal/gitutil"
	"github.com/tak848/ccgate/internal/metrics"
	"github.com/tak848/ccgate/internal/prompt"
)

// Target is an AI tool whose permission requests ccgate judges.
type Target struct {
	// Name is the subcommand, such as "claude".
	Name string
	// ShellTool is the tool that runs a command.
	ShellTool string
	// Options are what Run gets for this tool.
	Options []Option
	// LoadOptions says where the config is.
	LoadOptions func() (config.LoadOptions, error)
	// ToolCalls lists the calls of a tool in a transcript, oldest first. It
	// is nil when ccgate does not read the tool's transcripts.
	ToolCalls func(transcriptPath, tool string) ([]ToolCall, error)
}

// ToolCall is a tool call in a transcript.
type ToolCall struct {
	Input json.RawMessage
	// End is the position in the transcript after the call.
	End int64
}

func (t Target) options() runtimeOptions {
	var ro runtimeOptions
	for _, fn := range t.Options {
		fn(&ro)
	}
	return ro
}

// Judge decides the request as the hook does, but records nothing and
// prints nothing.
func (t Target) Judge(ctx context.Context, lr config.LoadResult, in HookInput) metrics.Entry {
	_, _, entry, _ := judge(ctx, lr, in, t.options()) // the entry has the error
	return entry
}

// Conversation returns what the LLM could see of a session when the
// transcript had the size.
func (t Target) Conversation(transcriptPath string, size int64) []prompt.ConversationEntry {
	ro := t.options()
	if ro.loadConversation == nil || transcriptPath == "" {
		return nil
	}
	return ro.loadConversation(transcriptPath, size)
}

// HookFiles lists the settings files in which the hook can be registered.
func (t Target) HookFiles(cwd string) []string {
	ro := t.options()
	if ro.hookFiles == nil {
		return nil
	}
	root := cwd
	if repoRoot, err := gitutil.RepoRoot(cwd); err == nil {
		root = repoRoot
	}
	return ro.hookFiles(root)
}
