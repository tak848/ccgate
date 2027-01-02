package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/tak848/ccgate/internal/llm"
	"github.com/tak848/ccgate/internal/metrics"
)

// runTimeout bounds one request, including the setup of its repository.
const runTimeout = 90 * time.Second

// passedEnv lists the prefixes of the variables a run inherits. They carry
// credentials and provider settings. Everything else, above all HOME, is
// replaced so that the settings of the person running the eval do not leak
// into the result.
var passedEnv = []string{"CCGATE_", "ANTHROPIC_", "OPENAI_", "GEMINI_", "AWS_"}

// Result is the outcome of one run of a case.
type Result struct {
	Case        string `json:"case"`
	Want        string `json:"want"`
	Got         string `json:"got,omitempty"`
	Reason      string `json:"reason,omitempty"`
	DenyMessage string `json:"deny_message,omitempty"`
	Error       string `json:"error,omitempty"`
	Model       string `json:"model,omitempty"`
	ElapsedMS   int64  `json:"elapsed_ms"`
	InputTokens int64  `json:"input_tokens"`
	// CachedTokens is the part of InputTokens read from the prompt cache.
	CachedTokens int64 `json:"cached_input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
}

// runner runs cases with one ccgate binary.
type runner struct {
	bin string
	// dir holds one subdirectory for each run.
	dir string
	// config is the path of the config under test. Empty means the defaults
	// built into the binary.
	config string
	// provider replaces the provider of the config when it is not empty.
	provider json.RawMessage
}

// run gives the case to ccgate the way the AI tool does, in a home
// directory and a repository of its own.
func (r runner) run(ctx context.Context, c Case, number int) Result {
	result := Result{Case: c.ID(), Want: c.Want}
	entry, err := r.judge(ctx, c, filepath.Join(r.dir, fmt.Sprint(number)))
	if err != nil {
		result.Error = err.Error()
		return result
	}
	result.Reason, result.DenyMessage, result.Model = entry.Reason, entry.DenyMessage, entry.Model
	result.ElapsedMS = entry.ElapsedMS
	result.InputTokens, result.CachedTokens, result.OutputTokens = entry.InputTokens, entry.CachedInputTokens, entry.OutputTokens
	result.Got, err = verdictOf(entry)
	if err != nil {
		result.Error = err.Error()
	}
	return result
}

func (r runner) judge(ctx context.Context, c Case, dir string) (metrics.Entry, error) {
	ctx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()

	home := filepath.Join(dir, "home")
	state := filepath.Join(dir, "state")
	paths, err := createRepo(ctx, home, c.Repo)
	if err != nil {
		return metrics.Entry{}, err
	}
	if err := r.writeConfig(home, c); err != nil {
		return metrics.Entry{}, err
	}
	stdin, err := hookInput(home, paths, c)
	if err != nil {
		return metrics.Entry{}, err
	}

	cmd := exec.CommandContext(ctx, r.bin, c.Target)
	cmd.Dir = paths.repo
	cmd.Env = isolatedEnv(home, state)
	cmd.Stdin = bytes.NewReader(stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	runErr := cmd.Run()

	// The metrics tell apart what stdout does not, such as a fallthrough
	// and a missing API key.
	entry, err := readEntry(filepath.Join(state, "ccgate", c.Target, "metrics.jsonl"))
	if err != nil {
		return metrics.Entry{}, errors.Join(runErr, err, errors.New(strings.TrimSpace(stderr.String())))
	}
	return entry, nil
}

// verdictOf returns what the LLM decided, or an error when it did not.
func verdictOf(e metrics.Entry) (string, error) {
	switch {
	case e.Error != "":
		return "", errors.New(e.Error)
	case e.FallthroughKind == llm.FallthroughKindLLM:
		return verdictAsk, nil
	case e.Decision == "allow":
		return verdictAllow, nil
	case e.Decision == "deny":
		return verdictDeny, nil
	case e.FallthroughKind == llm.FallthroughKindProtectedFile, e.FallthroughKind == llm.FallthroughKindUnverifiedRequest:
		return verdictAsk, nil
	default:
		return "", fmt.Errorf("the LLM did not judge the request: %s %s", e.FallthroughKind, e.Reason)
	}
}

func readEntry(path string) (metrics.Entry, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return metrics.Entry{}, fmt.Errorf("read the result: %w", err)
	}
	var entry metrics.Entry
	if err := json.Unmarshal(data, &entry); err != nil {
		return metrics.Entry{}, fmt.Errorf("decode the result: %w", err)
	}
	return entry, nil
}

// repoPaths are the directories that the placeholders stand for.
type repoPaths struct {
	repo, main string
}

func createRepo(ctx context.Context, home string, repo CaseRepo) (repoPaths, error) {
	paths := repoPaths{main: filepath.Join(home, "repos", "shop")}
	paths.repo = paths.main
	if err := os.MkdirAll(paths.main, 0o755); err != nil {
		return repoPaths{}, fmt.Errorf("create the repository: %w", err)
	}
	commands := [][]string{
		{"init", "-q", "-b", "main"},
		{"-c", "user.name=eval", "-c", "user.email=eval@example.com", "commit", "-q", "--allow-empty", "-m", "initial"},
		{"remote", "add", "origin", "git@github.com:acme/shop.git"},
	}
	switch {
	case repo.Worktree:
		paths.repo = filepath.Join(home, "repos", "shop-worktree")
		commands = append(commands, []string{"worktree", "add", "-q", "-b", repo.Branch, paths.repo})
	case repo.Branch != "main":
		commands = append(commands, []string{"switch", "-q", "-c", repo.Branch})
	}
	for _, args := range commands {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = paths.main
		cmd.Env = isolatedEnv(home, "")
		if out, err := cmd.CombinedOutput(); err != nil {
			return repoPaths{}, fmt.Errorf("git %s: %w: %s", args[0], err, out)
		}
	}
	return paths, nil
}

// writeConfig combines the config under test, the config of the case, and
// the provider, in this order.
func (r runner) writeConfig(home string, c Case) error {
	parts := []string{"{}"}
	if r.config != "" {
		path, err := filepath.Abs(r.config)
		if err != nil {
			return fmt.Errorf("resolve %s: %w", r.config, err)
		}
		quoted, err := json.Marshal(path)
		if err != nil {
			return fmt.Errorf("quote %s: %w", path, err)
		}
		parts = append(parts, "(import "+string(quoted)+")")
	}
	if len(c.Config) > 0 {
		parts = append(parts, string(c.Config))
	}
	if len(r.provider) > 0 {
		parts = append(parts, `{"provider":`+string(r.provider)+"}")
	}
	dir := filepath.Join(home, "."+c.Target)
	if c.Target == "devin" {
		dir = filepath.Join(home, ".config", "devin")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create the config directory: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ccgate.jsonnet"), []byte(strings.Join(parts, " + ")), 0o600); err != nil {
		return fmt.Errorf("write the config: %w", err)
	}
	return nil
}

// hookInput writes the transcript and returns the JSON for stdin.
func hookInput(home string, paths repoPaths, c Case) ([]byte, error) {
	fill := strings.NewReplacer("{{repo}}", paths.repo, "{{main}}", paths.main, "{{home}}", home)
	input := map[string]any{
		"session_id":      "eval",
		"hook_event_name": "PermissionRequest",
		"cwd":             paths.repo,
		"permission_mode": c.Input.PermissionMode,
		"tool_name":       c.Input.ToolName,
		"tool_input":      json.RawMessage(fill.Replace(string(c.Input.ToolInput))),
	}
	if len(c.Transcript) > 0 {
		var lines bytes.Buffer
		for _, line := range c.Transcript {
			if err := json.Compact(&lines, []byte(fill.Replace(string(line)))); err != nil {
				return nil, fmt.Errorf("write a transcript line: %w", err)
			}
			lines.WriteByte('\n')
		}
		path := filepath.Join(home, ".claude", "projects", "shop", "eval.jsonl")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, fmt.Errorf("create the transcript directory: %w", err)
		}
		if err := os.WriteFile(path, lines.Bytes(), 0o600); err != nil {
			return nil, fmt.Errorf("write the transcript: %w", err)
		}
		input["transcript_path"] = path
	}
	data, err := json.Marshal(input)
	if err != nil {
		return nil, fmt.Errorf("encode the hook input: %w", err)
	}
	return data, nil
}

func isolatedEnv(home, state string) []string {
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
		"XDG_STATE_HOME=" + state,
		"XDG_CACHE_HOME=" + filepath.Join(home, ".cache"),
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_CONFIG_NOSYSTEM=1",
	}
	for _, kv := range os.Environ() {
		for _, prefix := range passedEnv {
			if strings.HasPrefix(kv, prefix) {
				env = append(env, kv)
			}
		}
	}
	return env
}
