package runner

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"

	"github.com/tak848/ccgate/internal/config"
	"github.com/tak848/ccgate/internal/gitutil"
)

// protectedFiles are the files that ccgate's decisions rest on: its config,
// the settings that register the hook, the transcript, and its own records.
// A write to one of them always goes to the user.
//
// Detection is best effort. A path that only exists once the command runs,
// such as one built inside a script file, is not seen.
type protectedFiles []string

func newProtectedFiles(lr config.LoadResult, in HookInput, hookFiles func(projectRoot string) []string) protectedFiles {
	logPath, metricsPath := lr.Config.ResolveLogPath(), lr.Config.ResolveMetricsPath()
	files := slices.Concat(lr.Files, []string{in.TranscriptPath, logPath, logPath + ".1", metricsPath, metricsPath + ".1"})
	if hookFiles != nil {
		root := in.Cwd
		if repoRoot, err := gitutil.RepoRoot(in.Cwd); err == nil {
			root = repoRoot
		}
		files = append(files, hookFiles(root)...)
		if mainRoot := gitutil.MainWorktreeRoot(in.Cwd); mainRoot != "" {
			files = append(files, hookFiles(mainRoot)...)
		}
	}
	var all []string
	for _, file := range files {
		if file != "" {
			all = append(all, filepath.Clean(file), realPath(file))
		}
	}
	return uniqueNonEmpty(all)
}

// realPath resolves the symlinks in path. The file itself may not exist.
func realPath(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	dir := filepath.Dir(path)
	if dir == path {
		return path
	}
	return filepath.Join(realPath(dir), filepath.Base(path))
}

// match returns the protected file that path names. Case is ignored because
// common file systems ignore it.
func (p protectedFiles) match(path string) (string, bool) {
	for _, candidate := range []string{filepath.Clean(path), realPath(path)} {
		for _, file := range p {
			if strings.EqualFold(file, candidate) {
				return file, true
			}
		}
	}
	return "", false
}

// below returns a protected file inside the directory dir.
func (p protectedFiles) below(dir string) (string, bool) {
	for _, candidate := range []string{filepath.Clean(dir), realPath(dir)} {
		prefix := strings.ToLower(strings.TrimSuffix(candidate, string(filepath.Separator)) + string(filepath.Separator))
		for _, file := range p {
			if strings.HasPrefix(strings.ToLower(file), prefix) {
				return file, true
			}
		}
	}
	return "", false
}

// writtenBy returns the protected file that the request may write to.
func (p protectedFiles) writtenBy(in HookInput) (string, bool) {
	if len(p) == 0 {
		return "", false
	}
	switch in.ToolName {
	case "Read", "Glob", "Grep", "read", "glob", "grep":
		return "", false
	case "Write", "Edit", "MultiEdit", "write", "edit":
		return p.firstMatch(expandPaths(in.Cwd, in.ToolInput.FilePath))
	case "Bash", "Monitor", "exec":
		return p.writtenByShell(in.Cwd, in.ToolInput.Command)
	case "apply_patch":
		return p.firstMatch(expandPaths(in.Cwd, patchedFiles(in.ToolInputRaw)...))
	default:
		return p.firstMatch(expandPaths(in.Cwd, pathArguments(in)...))
	}
}

func (p protectedFiles) firstMatch(paths []string) (string, bool) {
	for _, path := range paths {
		if file, ok := p.match(path); ok {
			return file, true
		}
	}
	return "", false
}

// patchHeader matches the lines of an apply_patch input that name a file.
var patchHeader = regexp.MustCompile(`(?m)^\*\*\* (?:(?:Add|Update|Delete) File|Move to): (.+?)\s*$`)

func patchedFiles(raw json.RawMessage) []string {
	var files []string
	for _, text := range stringValues(raw) {
		for _, m := range patchHeader.FindAllStringSubmatch(text, -1) {
			files = append(files, m[1])
		}
	}
	return files
}

// readingTool matches the names of MCP tools that only read.
var readingTool = regexp.MustCompile(`(?i)(^|[_-])(read|get|list|search|find|view|stat)([_-]|$)`)

// pathArguments returns the arguments of other tools, mostly MCP ones, that
// could name a file to write.
func pathArguments(in HookInput) []string {
	if readingTool.MatchString(in.ToolName) {
		return nil
	}
	var paths []string
	for _, value := range stringValues(in.ToolInputRaw) {
		if looksLikePathToken(value) {
			paths = append(paths, value)
		}
	}
	return paths
}

// stringValues returns every string inside a JSON value.
func stringValues(raw json.RawMessage) []string {
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil
	}
	var out []string
	var walk func(any)
	walk = func(v any) {
		switch v := v.(type) {
		case string:
			out = append(out, v)
		case []any:
			for _, item := range v {
				walk(item)
			}
		case map[string]any:
			for _, item := range v {
				walk(item)
			}
		}
	}
	walk(decoded)
	return out
}

var (
	// readingCommands do not write to the files in their arguments.
	readingCommands = []string{
		"cat", "head", "tail", "less", "more", "bat", "grep", "egrep", "fgrep", "rg", "jq", "ls", "stat", "file", "wc",
		"diff", "cmp", "md5", "md5sum", "shasum", "sha256sum", "cut", "uniq", "sort", "awk", "test", "[", "echo", "printf",
		"readlink", "realpath", "basename", "dirname", "source", ".", "ccgate", "jsonnet",
	}
	// writingGit are the git subcommands that change the files they name.
	writingGit = []string{"checkout", "restore", "mv", "rm", "stash", "clean"}
	// copyingCommands write only to their last argument.
	copyingCommands = []string{"cp", "install", "ln", "rsync", "scp"}
	// removingCommands also affect everything below a directory.
	removingCommands = []string{"rm", "mv", "unlink", "rmdir"}
	// shells run their argument or here-doc as another command.
	shells = []string{"sh", "bash", "zsh", "eval"}
	// interpreters run code from an argument or a here-doc.
	interpreters = []string{"python", "python3", "uv", "uvx", "node", "deno", "bun", "ruby", "perl", "osascript"}

	// writingCode matches what code for an interpreter needs to change a
	// file, so that code which only reads one is left alone.
	writingCode = regexp.MustCompile(`(?i)write|rename|unlink|remove|copy|move|truncate|\bdump\(|['"][rb]*[wax][b+]*['"]`)
)

// writtenByShell looks for a redirection into a protected file, a command
// that may write to one of its arguments, and code that names one.
func (p protectedFiles) writtenByShell(cwd, command string) (string, bool) {
	tree, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(command), "")
	if err != nil {
		// Without a syntax tree, reading and writing look the same.
		return p.namedIn(command)
	}
	s := shellWrites{protected: p, dirs: []string{cwd}, words: &bashPathCollector{cwd: cwd, cfg: expandConfig()}}
	syntax.Walk(tree, s.visit)
	return s.found, s.found != ""
}

// shellWrites is the state of one writtenByShell call.
type shellWrites struct {
	protected protectedFiles
	words     *bashPathCollector
	// dirs are the directories a relative path can start from: the working
	// directory and those of the cd commands so far.
	dirs  []string
	found string
}

func (s *shellWrites) visit(node syntax.Node) bool {
	if s.found != "" {
		return false
	}
	switch n := node.(type) {
	case *syntax.Stmt:
		s.redirects(n)
	case *syntax.CallExpr:
		s.call(n.Args)
	}
	return true
}

func (s *shellWrites) redirects(stmt *syntax.Stmt) {
	name := ""
	if call, ok := stmt.Cmd.(*syntax.CallExpr); ok && len(call.Args) > 0 {
		name = commandName(call.Args[0])
	}
	for _, r := range stmt.Redirs {
		switch {
		case r.Hdoc != nil:
			s.code(name, r.Hdoc)
		case r.Op != syntax.RdrIn && redirectNamesFile(r):
			s.paths(r.Word)
		}
	}
}

func (s *shellWrites) call(args []*syntax.Word) {
	if len(args) < 2 {
		return
	}
	name, rest := commandName(args[0]), args[1:]
	last := rest[len(rest)-1]
	switch {
	case name == "cd":
		if dir, ok := s.words.literal(last); ok {
			s.dirs = append(s.dirs, resolvePath(s.dirs[len(s.dirs)-1], dir))
		}
	case slices.Contains(readingCommands, name), name == "sed" && !editsInPlace(rest), name == "git" && !gitWrites(rest):
	case slices.Contains(copyingCommands, name):
		s.paths(last)
		s.copiedInto(last, rest[:len(rest)-1])
	default:
		for _, arg := range rest {
			s.paths(arg)
			s.code(name, arg)
			if slices.Contains(removingCommands, name) {
				s.directory(arg)
			}
		}
		if name == "mv" {
			s.copiedInto(last, rest[:len(rest)-1])
		}
	}
}

// resolved returns every path that the value of w can stand for.
func (s *shellWrites) resolved(w *syntax.Word) []string {
	var values []string
	if v, ok := s.words.literal(w); ok {
		values = append(values, v)
	}
	if v, ok := s.words.valueAfterEquals(w); ok {
		values = append(values, v)
	}
	var out []string
	for _, v := range values {
		for _, dir := range s.dirs {
			out = append(out, resolvePath(dir, v))
		}
	}
	return out
}

func (s *shellWrites) paths(w *syntax.Word) {
	if file, ok := s.protected.firstMatch(s.resolved(w)); ok {
		s.found = file
	}
}

func (s *shellWrites) directory(w *syntax.Word) {
	for _, path := range s.resolved(w) {
		if file, ok := s.protected.below(path); ok {
			s.found = file
			return
		}
	}
}

// copiedInto covers a destination that is a directory.
func (s *shellWrites) copiedInto(dest *syntax.Word, sources []*syntax.Word) {
	for _, dir := range s.resolved(dest) {
		for _, source := range sources {
			if v, ok := s.words.literal(source); ok {
				if file, ok := s.protected.match(filepath.Join(dir, filepath.Base(v))); ok {
					s.found = file
					return
				}
			}
		}
	}
}

// code checks the text that the command name runs as code.
func (s *shellWrites) code(name string, w *syntax.Word) {
	isShell := slices.Contains(shells, name)
	if !isShell && !slices.Contains(interpreters, name) {
		return
	}
	text, ok := s.words.literal(w)
	if !ok {
		// Part of the text is only known when it runs. Check the rest.
		var b strings.Builder
		if err := syntax.NewPrinter().Print(&b, w); err != nil {
			return
		}
		text = b.String()
	}
	if isShell {
		if file, ok := s.protected.writtenByShell(s.dirs[len(s.dirs)-1], text); ok {
			s.found = file
		}
		return
	}
	if !writingCode.MatchString(text) {
		return
	}
	if file, ok := s.protected.namedIn(text); ok {
		s.found = file
	}
}

// pathTail is how many elements of a path namedIn looks for. Two tell
// .claude/settings.json from any other settings.json.
const pathTail = 2

// namedIn returns the protected file whose path, or the end of it, is in
// text.
func (p protectedFiles) namedIn(text string) (string, bool) {
	text = strings.ToLower(filepath.ToSlash(text))
	for _, file := range p {
		parts := strings.Split(strings.ToLower(filepath.ToSlash(file)), "/")
		if strings.Contains(text, strings.Join(parts[max(len(parts)-pathTail, 0):], "/")) {
			return file, true
		}
	}
	return "", false
}

func commandName(w *syntax.Word) string { return filepath.Base(w.Lit()) }

// editsInPlace reports whether sed gets -i, alone or among other short
// options.
func editsInPlace(args []*syntax.Word) bool {
	return slices.ContainsFunc(args, func(w *syntax.Word) bool {
		lit := w.Lit()
		if strings.HasPrefix(lit, "--") {
			return strings.HasPrefix(lit, "--in-place")
		}
		return strings.HasPrefix(lit, "-") && strings.Contains(lit, "i")
	})
}

func gitWrites(args []*syntax.Word) bool {
	for i := 0; i < len(args); i++ {
		switch lit := args[i].Lit(); {
		case lit == "-C" || lit == "-c":
			i++
		case strings.HasPrefix(lit, "-"):
		default:
			return slices.Contains(writingGit, lit)
		}
	}
	return false
}
