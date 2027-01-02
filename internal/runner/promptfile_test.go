package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/tak848/ccgate/internal/config"
	"github.com/tak848/ccgate/internal/llm"
)

func listFiles(t *testing.T, dir string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*"))
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestSaveSystemPromptKeepsOneFilePerPrompt(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), promptDirName)

	first := saveSystemPrompt(dir, "rules A")
	again := saveSystemPrompt(dir, "rules A")
	other := saveSystemPrompt(dir, "rules B")

	if first != again || first == other {
		t.Errorf("paths = %q, %q, %q; want the first two equal and the third different", first, again, other)
	}
	if files := listFiles(t, dir); len(files) != 2 {
		t.Errorf("files = %v, want 2", files)
	}
	for path, want := range map[string]string{first: "rules A", other: "rules B"} {
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Errorf("%s = %q, want %q", path, got, want)
		}
	}
}

func TestSaveSystemPromptConcurrent(t *testing.T) {
	t.Parallel()
	const hooks = 20
	dir := filepath.Join(t.TempDir(), promptDirName)

	paths := make([]string, hooks)
	var wg sync.WaitGroup
	for i := range hooks {
		wg.Go(func() { paths[i] = saveSystemPrompt(dir, "same rules") })
	}
	wg.Wait()

	for _, path := range paths {
		if got, err := os.ReadFile(path); err != nil || string(got) != "same rules" {
			t.Errorf("read %q = %q, %v", path, got, err)
		}
	}
	if files := listFiles(t, dir); len(files) != 1 {
		t.Errorf("files = %v, want only the prompt and no temporary files", files)
	}
}

func TestRunSavesSystemPromptNextToLog(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		logDisabled string
		wantFiles   int
	}{
		"log enabled":  {logDisabled: "false", wantFiles: 1},
		"log disabled": {logDisabled: "true", wantFiles: 0},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			opts := config.LoadOptions{
				EmbedDefaults:      `{provider: {name: 'anthropic', model: 'test', auth: {type: 'profile'}}, log_disabled: ` + tt.logDisabled + `}`,
				DefaultLogPath:     filepath.Join(dir, "ccgate.log"),
				DefaultMetricsPath: filepath.Join(dir, "metrics.jsonl"),
			}
			factory := WithProviderFactory(func(string, config.ProviderConfig, string, string) llm.Provider { return allowProvider{} })
			for range 2 {
				var out strings.Builder
				if code := Run(strings.NewReader(`{"tool_name":"Bash","tool_input":{"command":"ls"}}`), &out, opts, factory); code != 0 {
					t.Fatalf("Run() = %d", code)
				}
			}
			if files := listFiles(t, filepath.Join(dir, promptDirName)); len(files) != tt.wantFiles {
				t.Errorf("prompt files = %v, want %d", files, tt.wantFiles)
			}
		})
	}
}

// allowProvider allows every request.
type allowProvider struct{}

func (allowProvider) Decide(context.Context, llm.Prompt) (llm.Result, error) {
	return llm.Result{Output: llm.Output{Behavior: llm.BehaviorAllow, Reason: "stub"}}, nil
}
