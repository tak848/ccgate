package runner

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/tak848/ccgate/internal/config"
)

func promptFiles(t *testing.T, logPath string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(filepath.Dir(logPath), promptDirName, "*"))
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestSaveSystemPromptKeepsOneFilePerPrompt(t *testing.T) {
	t.Parallel()
	cfg := config.Config{LogPath: filepath.Join(t.TempDir(), "ccgate.log")}

	first := saveSystemPrompt(cfg, "rules A")
	again := saveSystemPrompt(cfg, "rules A")
	other := saveSystemPrompt(cfg, "rules B")

	if first != again || first == other {
		t.Errorf("paths = %q, %q, %q; want the first two equal and the third different", first, again, other)
	}
	if files := promptFiles(t, cfg.LogPath); len(files) != 2 {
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
	cfg := config.Config{LogPath: filepath.Join(t.TempDir(), "ccgate.log")}

	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			path := saveSystemPrompt(cfg, "same rules")
			if got, err := os.ReadFile(path); err != nil || string(got) != "same rules" {
				t.Errorf("read %q = %q, %v", path, got, err)
			}
		})
	}
	wg.Wait()
	if files := promptFiles(t, cfg.LogPath); len(files) != 1 {
		t.Errorf("files = %v, want only the prompt and no temporary files", files)
	}
}

func TestSaveSystemPromptLogDisabled(t *testing.T) {
	t.Parallel()
	disabled := true
	cfg := config.Config{LogPath: filepath.Join(t.TempDir(), "ccgate.log"), LogDisabled: &disabled}

	if path := saveSystemPrompt(cfg, "rules"); path != "" {
		t.Errorf("path = %q, want none", path)
	}
	if files := promptFiles(t, cfg.LogPath); len(files) != 0 {
		t.Errorf("files = %v, want none", files)
	}
}
