package metrics

import "time"

// ToolInputFields is the structured subset of HookToolInput recorded in metrics.
// Only command/file_path/path/pattern are captured; content/content_updates are
// intentionally omitted to keep JSONL compact and avoid storing file contents.
type ToolInputFields struct {
	Command  string `json:"command,omitempty"`
	FilePath string `json:"file_path,omitempty"`
	Path     string `json:"path,omitempty"`
	Pattern  string `json:"pattern,omitempty"`
}

// Entry represents a single ccgate invocation for metrics.
//
// Forced is true when an LLM fallthrough was overridden by
// fallthrough_strategy=allow|deny. In that case Decision holds the forced
// allow/deny while FallthroughKind retains "llm" so that audits can recover
// the original uncertainty signal.
//
// CredentialSource is populated only when FallthroughKind is
// "credential_unavailable" — it's the secret-free origin label
// ("exec"/"file"/"cache"/"lock") that the keystore returned, so
// the metrics report can group the same Reason by where it actually
// failed without surfacing helper command strings or cache paths.
// Values mirror keystore.Source* constants and the auth.type
// discriminator: "exec" lines up with auth.type=exec and "file"
// with auth.type=file.
type Entry struct {
	// ID names the entry in `ccgate <target> log`.
	ID               string    `json:"id,omitempty"`
	Timestamp        time.Time `json:"ts"`
	SessionID        string    `json:"sid,omitempty"`
	ToolName         string    `json:"tool"`
	PermissionMode   string    `json:"perm_mode"`
	Decision         string    `json:"decision"`
	FallthroughKind  string    `json:"ft_kind,omitempty"`
	Forced           bool      `json:"forced,omitempty"`
	Reason           string    `json:"reason,omitempty"`
	CredentialSource string    `json:"credential_source,omitempty"`
	DenyMessage      string    `json:"deny_msg,omitempty"`
	Model            string    `json:"model,omitempty"`
	InputTokens      int64     `json:"in_tok,omitempty"`
	// CachedInputTokens is the part of InputTokens the provider read from
	// its prompt cache, which costs less.
	CachedInputTokens int64           `json:"cached_in_tok,omitempty"`
	OutputTokens      int64           `json:"out_tok,omitempty"`
	ElapsedMS         int64           `json:"elapsed_ms"`
	Error             string          `json:"error,omitempty"`
	ToolInput         ToolInputFields `json:"tool_input,omitzero"`

	// Cwd, TranscriptPath and TranscriptSize are enough to judge the request
	// again. The conversation is not copied: the first TranscriptSize bytes
	// of the transcript are what the LLM could see.
	Cwd            string `json:"cwd,omitempty"`
	TranscriptPath string `json:"transcript,omitempty"`
	TranscriptSize int64  `json:"transcript_size,omitempty"`
	// ToolInputHash finds the full input in the transcript. See
	// HashToolInput.
	ToolInputHash string `json:"tool_input_hash,omitempty"`
	// UserRequest quotes what the user said when the operation was allowed
	// because of it.
	UserRequest string `json:"user_request,omitempty"`
}
