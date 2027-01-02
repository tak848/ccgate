package claude

import (
	"strings"
	"testing"

	"github.com/tak848/ccgate/internal/config"
)

func TestClaudeTargetSectionHonorsPromptContextFlags(t *testing.T) {
	t.Parallel()

	for name, include := range map[string]bool{"included": true, "left out": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := config.Default()
			cfg.IncludeSettingsPermissionsInPrompt = &include
			if got := claudeTargetSection(cfg); strings.Contains(got, "settings_permissions") != include {
				t.Fatalf("include = %v, but the section is:\n%s", include, got)
			}
		})
	}
}
