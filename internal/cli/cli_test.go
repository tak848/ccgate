package cli

import (
	"bytes"
	"strings"
	"testing"
)

// A hook that is registered with --config but without --dry-run would judge
// by other rules than the user thinks, so it has to fail.
func TestFlagsThatNeedAnother(t *testing.T) {
	t.Parallel()

	for name, args := range map[string][]string{
		"claude config": {"claude", "--config", "cli.go"},
		"codex config":  {"codex", "--config", "cli.go"},
		"devin json":    {"devin", "--json"},
		"log input":     {"claude", "log", "--input"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			if code := Run("test", args, strings.NewReader(`{}`), &stdout, &stderr); code != exitUsage || stdout.Len() != 0 || stderr.Len() == 0 {
				t.Errorf("exit %d, stdout %q, stderr %q, want exit %d and only an error", code, stdout.String(), stderr.String(), exitUsage)
			}
		})
	}
}
