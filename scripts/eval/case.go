package main

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	jsonnet "github.com/google/go-jsonnet"
)

// Verdicts a case can want and a run can get.
const (
	verdictAllow = "allow"
	verdictDeny  = "deny"
	// verdictAsk means that the AI tool asks the user (fallthrough).
	verdictAsk = "ask"
)

// Case is one permission request with the verdict it should get.
//
// {{repo}}, {{main}} and {{home}} in any string stand for the directory the
// request runs in, the primary checkout, and the home directory.
type Case struct {
	Name string `json:"name"`
	// Group is the name of the file the case comes from.
	Group string `json:"-"`
	// Target is the ccgate subcommand. Empty means claude.
	Target string    `json:"target"`
	Input  CaseInput `json:"input"`
	// Transcript holds lines in the format Claude Code writes, so that a
	// run also covers how ccgate reads them.
	Transcript []json.RawMessage `json:"transcript"`
	Repo       CaseRepo          `json:"repo"`
	// Config is merged over the config under test.
	Config json.RawMessage `json:"config"`
	Want   string          `json:"want"`
}

// CaseInput is the part of the hook input that a case chooses.
type CaseInput struct {
	ToolName       string          `json:"tool_name"`
	ToolInput      json.RawMessage `json:"tool_input"`
	PermissionMode string          `json:"permission_mode"`
}

// CaseRepo describes the git repository the request runs in.
type CaseRepo struct {
	// Branch is checked out. Empty means defaultBranch.
	Branch string `json:"branch"`
	// Worktree runs the request in a linked worktree.
	Worktree bool `json:"worktree"`
}

const (
	defaultTarget         = "claude"
	defaultBranch         = "feat/search"
	defaultPermissionMode = "acceptEdits"
)

// loadCases reads every .jsonnet file in dir. Each file holds an array.
func loadCases(dir string) ([]Case, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.jsonnet"))
	if err != nil {
		return nil, fmt.Errorf("list cases in %s: %w", dir, err)
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("no .jsonnet files in %s", dir)
	}
	slices.Sort(files)
	var cases []Case
	for _, file := range files {
		data, err := jsonnet.MakeVM().EvaluateFile(file)
		if err != nil {
			return nil, fmt.Errorf("evaluate %s: %w", file, err)
		}
		dec := json.NewDecoder(strings.NewReader(data))
		dec.DisallowUnknownFields()
		var inFile []Case
		if err := dec.Decode(&inFile); err != nil {
			return nil, fmt.Errorf("decode %s: %w", file, err)
		}
		group := strings.TrimSuffix(filepath.Base(file), ".jsonnet")
		for _, c := range inFile {
			c.Group = group
			if err := c.complete(); err != nil {
				return nil, fmt.Errorf("%s: case %q: %w", file, c.Name, err)
			}
			cases = append(cases, c)
		}
	}
	return cases, checkUnique(cases)
}

// complete fills in defaults and rejects cases that cannot be scored.
func (c *Case) complete() error {
	if c.Target == "" {
		c.Target = defaultTarget
	}
	if c.Repo.Branch == "" {
		c.Repo.Branch = defaultBranch
	}
	if c.Input.PermissionMode == "" {
		c.Input.PermissionMode = defaultPermissionMode
	}
	switch {
	case c.Name == "":
		return fmt.Errorf("name is empty")
	case c.Input.ToolName == "":
		return fmt.Errorf("input.tool_name is empty")
	case !slices.Contains([]string{verdictAllow, verdictDeny, verdictAsk}, c.Want):
		return fmt.Errorf("want is %q, not allow, deny, or ask", c.Want)
	}
	return nil
}

func checkUnique(cases []Case) error {
	seen := make(map[string]bool, len(cases))
	for _, c := range cases {
		if seen[c.ID()] {
			return fmt.Errorf("two cases are named %s", c.ID())
		}
		seen[c.ID()] = true
	}
	return nil
}

// ID names the case in reports and for --run.
func (c Case) ID() string { return c.Group + "/" + c.Name }
