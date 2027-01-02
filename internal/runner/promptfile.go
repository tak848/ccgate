package runner

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/tak848/ccgate/internal/config"
)

const (
	// promptDirName is the directory next to the log file that holds the
	// system prompts.
	promptDirName = "prompts"

	// promptHashLen is how many hex digits of the SHA-256 name a prompt
	// file. A prompt changes only with the config or the ccgate version, so
	// few files exist and this many digits keep them apart.
	promptHashLen = 16
)

// saveSystemPrompt writes the system prompt to a file named after its
// content, unless that file exists, and returns the path for the log. The
// prompt is long and rarely changes, so writing it to the log on every
// request would fill the log with copies.
func saveSystemPrompt(cfg config.Config, system string) string {
	if cfg.IsLogDisabled() {
		return ""
	}
	sum := sha256.Sum256([]byte(system))
	dir := filepath.Join(filepath.Dir(cfg.ResolveLogPath()), promptDirName)
	path := filepath.Join(dir, hex.EncodeToString(sum[:])[:promptHashLen]+".txt")
	if err := writeFileOnce(path, system); err != nil {
		// The log is best effort and must not stop the decision.
		slog.Warn("cannot save the system prompt", "path", path, "error", err)
		return ""
	}
	return path
}

// writeFileOnce creates path with content if it does not exist. It writes to
// a temporary file first, so that a hook running at the same time never sees
// a partial file.
func writeFileOnce(path, content string) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("check %s: %w", path, err)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("create a temporary file in %s: %w", dir, err)
	}
	_, writeErr := tmp.WriteString(content)
	err = errors.Join(writeErr, tmp.Close())
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		return errors.Join(fmt.Errorf("write %s: %w", path, err), os.Remove(tmp.Name()))
	}
	return nil
}
