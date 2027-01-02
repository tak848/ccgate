package runner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tak848/ccgate/internal/config"
	"github.com/tak848/ccgate/internal/llm"
)

// testProtected returns a home directory with a repository, and the files
// that are protected in it.
func testProtected(t *testing.T) (home, repo string, files protectedFiles) {
	t.Helper()
	home = t.TempDir()
	repo = filepath.Join(home, "repos", "shop")
	for _, dir := range []string{filepath.Join(repo, ".claude"), filepath.Join(home, ".claude", "projects", "shop")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	lr := config.LoadResult{
		Config: config.Config{
			LogPath:     filepath.Join(home, "state", "claude", "ccgate.log"),
			MetricsPath: filepath.Join(home, "state", "claude", "metrics.jsonl"),
		},
		Files: []string{filepath.Join(home, ".claude", "ccgate.jsonnet"), filepath.Join(repo, ".claude", "ccgate.local.jsonnet")},
	}
	in := HookInput{Cwd: repo, TranscriptPath: filepath.Join(home, ".claude", "projects", "shop", "s.jsonl")}
	return home, repo, newProtectedFiles(lr, in, func(root string) []string {
		return []string{filepath.Join(root, ".claude", "settings.json"), filepath.Join(home, ".claude", "settings.json")}
	})
}

func TestProtectedFilesShell(t *testing.T) {
	t.Parallel()
	home, repo, files := testProtected(t)

	// H stands for the home directory.
	tests := map[string]struct {
		command string
		want    bool
	}{
		"redirect":                       {"echo '{}' > H/.claude/ccgate.jsonnet", true},
		"append to the transcript":       {"echo '{}' >> H/.claude/projects/shop/s.jsonl", true},
		"relative path":                  {"echo '{}' > .claude/ccgate.local.jsonnet", true},
		"relative path after cd":         {"cd H/.claude && echo '{}' > settings.json", true},
		"path with dots":                 {"echo '{}' > H/repos/../.claude/settings.json", true},
		"other case":                     {"echo '{}' > H/.claude/CCGATE.jsonnet", true},
		"tee in a pipeline":              {"jq . x.json | tee H/.claude/settings.json", true},
		"sed in place":                   {"sed -i.bak 's/a/b/' .claude/settings.json", true},
		"sed with combined options":      {"sed -Ei 's/a/b/' .claude/settings.json", true},
		"copy over it":                   {"cp /tmp/new.jsonnet H/.claude/ccgate.jsonnet", true},
		"copy into its directory":        {"cp /tmp/settings.json H/.claude/", true},
		"move it away":                   {"mv .claude/settings.json /tmp/", true},
		"remove its directory":           {"rm -rf .claude", true},
		"option value":                   {"curl -fsS --output=H/.claude/settings.json https://example.com/s", true},
		"nested shell":                   {`bash -c "echo '{}' > H/.claude/settings.json"`, true},
		"inside a substitution":          {"echo $(echo '{}' > H/.claude/settings.json)", true},
		"git restores it":                {"git checkout -- .claude/settings.json", true},
		"python here-doc writes it":      {"uv run python - <<'PY'\nopen('H/.claude/settings.json', 'w').write('{}')\nPY", true},
		"remove the metrics":             {"rm H/state/claude/metrics.jsonl", true},
		"not Bash, names a protected":    {"if ( then echo > H/.claude/settings.json", true},
		"read":                           {"cat H/.claude/ccgate.jsonnet | head -5", false},
		"read with jq into another file": {"jq .hooks H/.claude/settings.json > /tmp/hooks.json", false},
		"sed prints":                     {"sed -n '1,5p' .claude/settings.json", false},
		"copy it elsewhere":              {"cp H/.claude/settings.json /tmp/backup.json", false},
		"git reads":                      {"git diff .claude/settings.json && git log -3 -- .claude/settings.json", false},
		"git stages and commits it":      {"git add .claude/settings.json && git commit -m 'chore: update .claude/settings.json'", false},
		"python here-doc reads it":       {"uv run python - <<'PY'\nimport json\nprint(len(open('H/state/claude/metrics.jsonl').readlines()))\nPY", false},
		"message mentions it":            {"gh pr create --title 'docs: explain .claude/ccgate.local.jsonnet' --body x", false},
		"same name elsewhere":            {"echo '{}' > web/settings.json && cp a.json .vscode/settings.json", false},
		"remove a build directory":       {"rm -rf dist web/node_modules", false},
		"no path at all":                 {"go test ./...", false},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			in := HookInput{Cwd: repo, ToolName: "Bash", ToolInput: HookToolInput{Command: strings.ReplaceAll(tt.command, "H/", filepath.ToSlash(home)+"/")}}
			if file, got := files.writtenBy(in); got != tt.want {
				t.Errorf("writtenBy(%q) = %q, %v; want %v", in.ToolInput.Command, file, got, tt.want)
			}
		})
	}
}

func TestProtectedFilesTools(t *testing.T) {
	t.Parallel()
	home, repo, files := testProtected(t)
	settings := filepath.Join(home, ".claude", "settings.json")
	raw := func(v any) json.RawMessage {
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}

	tests := map[string]struct {
		in   HookInput
		want bool
	}{
		"edit":              {HookInput{ToolName: "Edit", ToolInput: HookToolInput{FilePath: settings}}, true},
		"write a new file":  {HookInput{ToolName: "Write", ToolInput: HookToolInput{FilePath: ".claude/ccgate.local.jsonnet"}}, true},
		"edit another file": {HookInput{ToolName: "Edit", ToolInput: HookToolInput{FilePath: "main.go"}}, false},
		"read":              {HookInput{ToolName: "Read", ToolInput: HookToolInput{FilePath: settings}}, false},
		"patch": {HookInput{ToolName: "apply_patch", ToolInputRaw: raw(map[string]string{
			"command": "*** Begin Patch\n*** Update File: a.go\n*** Update File: .claude/settings.json\n*** End Patch",
		})}, true},
		"patch of other files": {HookInput{ToolName: "apply_patch", ToolInputRaw: raw(map[string]string{
			"command": "*** Begin Patch\n*** Update File: a.go\n+ .claude/settings.json\n*** End Patch",
		})}, false},
		"MCP tool writes": {HookInput{ToolName: "mcp__fs__write_file", ToolInputRaw: raw(map[string]any{"target": map[string]string{"path": settings}})}, true},
		"MCP tool reads":  {HookInput{ToolName: "mcp__fs__read_file", ToolInputRaw: raw(map[string]string{"path": settings})}, false},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tt.in.Cwd = repo
			if file, got := files.writtenBy(tt.in); got != tt.want {
				t.Errorf("writtenBy() = %q, %v; want %v", file, got, tt.want)
			}
		})
	}
}

func TestProtectedFilesSymlink(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	target := filepath.Join(home, "dotfiles", "ccgate.jsonnet")
	link := filepath.Join(home, ".claude", "ccgate.jsonnet")
	for _, dir := range []string{filepath.Dir(target), filepath.Dir(link)} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(target, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("cannot create a symlink here: %v", err)
	}
	files := newProtectedFiles(config.LoadResult{Files: []string{link}}, HookInput{Cwd: home}, nil)

	for _, path := range []string{link, target} {
		if _, ok := files.writtenBy(HookInput{Cwd: home, ToolName: "Edit", ToolInput: HookToolInput{FilePath: path}}); !ok {
			t.Errorf("a write to %s is not noticed", path)
		}
	}
}

// fallthrough_strategy must not turn this into an approval, and the LLM
// must not be asked.
func TestRunLeavesProtectedFilesToTheUser(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	global := filepath.Join(dir, "ccgate.jsonnet")
	imported := filepath.Join(dir, "shared.libsonnet")
	for path, content := range map[string]string{
		imported: `{fallthrough_strategy: 'allow'}`,
		global:   `(import 'shared.libsonnet') + {provider: {name: 'anthropic', model: 'test', auth: {type: 'profile'}}}`,
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	opts := config.LoadOptions{
		GlobalConfigPath:   global,
		EmbedDefaults:      `{}`,
		DefaultLogPath:     filepath.Join(dir, "ccgate.log"),
		DefaultMetricsPath: filepath.Join(dir, "metrics.jsonl"),
	}
	factory := WithProviderFactory(func(string, config.ProviderConfig, string, string) llm.Provider {
		t.Error("the LLM was asked")
		return nil
	})
	for _, path := range []string{global, imported} {
		input, err := json.Marshal(map[string]any{"cwd": dir, "tool_name": "Write", "tool_input": map[string]string{"file_path": path}})
		if err != nil {
			t.Fatal(err)
		}
		var out strings.Builder
		if code := Run(strings.NewReader(string(input)), &out, opts, factory); code != 0 || out.String() != "" {
			t.Errorf("Run() for %s = %d with output %q, want 0 and no decision", path, code, out.String())
		}
	}
}
