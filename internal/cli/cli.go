// Package cli wires the kong subcommand tree for the ccgate binary.
//
// Layout:
//
//	ccgate                       (no args + stdin pipe) -> claude.Run     (permanent default)
//	ccgate claude                                       -> claude.Run     (explicit)
//	ccgate claude init                                  -> claude.Init
//	ccgate claude metrics                               -> claude.Metrics
//	ccgate claude --dry-run / log / check               -> inspect
//	ccgate codex / devin                                -> codex.Run / devin.Run (+ the same subcommands)
//	ccgate init / ccgate metrics                        -> deprecated     (exit 2 with migration hint)
//
// Bare `ccgate` is the canonical Claude Code hook invocation and will
// keep working forever — existing `~/.claude/settings.json` entries
// using `"command": "ccgate"` are not touched.
package cli

import (
	"fmt"
	"io"
	"os"

	"github.com/alecthomas/kong"
	"golang.org/x/term"

	"github.com/tak848/ccgate/internal/cmd/claude"
	"github.com/tak848/ccgate/internal/cmd/codex"
	"github.com/tak848/ccgate/internal/cmd/devin"
)

// CLI is the kong-bound root command tree.
type CLI struct {
	Version kong.VersionFlag `help:"Print version and exit."`

	Claude  ClaudeCmd            `cmd:"" help:"Run the Claude Code PermissionRequest hook (or manage its config / metrics). With no sub-sub-command, runs the hook from stdin."`
	Codex   CodexCmd             `cmd:"" help:"Run the OpenAI Codex CLI PermissionRequest hook (experimental). With no sub-sub-command, runs the hook from stdin."`
	Devin   DevinCmd             `cmd:"" help:"Run the Devin PermissionRequest hook. With no sub-sub-command, runs the hook from stdin."`
	Clm     ClaudeMetricsCmd     `cmd:"" help:"Shortcut for 'ccgate claude metrics'."`
	Com     CodexMetricsCmd      `cmd:"" help:"Shortcut for 'ccgate codex metrics'."`
	Dvm     DevinMetricsCmd      `cmd:"" help:"Shortcut for 'ccgate devin metrics'."`
	Init    DeprecatedInitCmd    `cmd:"" help:"[removed in v0.6] Use 'ccgate claude init', 'ccgate codex init', or 'ccgate devin init' instead."`
	Metrics DeprecatedMetricsCmd `cmd:"" help:"[removed in v0.6] Use 'ccgate claude metrics', 'ccgate codex metrics', or 'ccgate devin metrics' instead."`
}

// Run is the binary entry point. main() should call cli.Run with the
// process's args/stdin/stdout/stderr and propagate the returned exit
// code.
func Run(version string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	// No args: behave like the legacy bare `ccgate` invocation —
	// pipe-driven hook on stdin, friendly usage on a tty. This path
	// must keep working forever; existing user settings refer to it.
	if len(args) == 0 {
		if isTerminal(stdin) {
			printUsage(stderr, version)
			return 0
		}
		return claude.Run(stdin, stdout)
	}

	var cli CLI
	parser, err := kong.New(&cli,
		kong.Name("ccgate"),
		kong.Description("ccgate -- PermissionRequest hook for AI coding tools (Claude Code, OpenAI Codex CLI, Devin).\nNo args + stdin pipe = Claude Code hook (legacy invocation, permanent)."),
		kong.Vars{"version": version},
		kong.Writers(stdout, stderr),
		kong.Exit(func(code int) {
			// kong calls Exit on --help / --version / parse errors.
			// We can't actually exit here without aborting the
			// caller; instead we rely on the int return below.
			// Empty body is intentional — see the panic recovery
			// in main() if this assumption ever changes.
			panic(kongExit{code: code})
		}),
	)
	if err != nil {
		fmt.Fprintf(stderr, "internal error: %v\n", err)
		return 1
	}

	defer func() {
		if r := recover(); r != nil {
			if exit, ok := r.(kongExit); ok {
				os.Exit(exit.code)
			}
			panic(r)
		}
	}()

	kctx, err := parser.Parse(args)
	if err != nil {
		parser.Errorf("%v", err)
		return 2
	}

	return dispatch(kctx, &cli, version, stdin, stdout, stderr)
}

// kongExit unwinds back to Run so we can translate kong's process-level
// exit semantics into the int the caller already returns.
type kongExit struct{ code int }

func dispatch(kctx *kong.Context, cli *CLI, version string, stdin io.Reader, stdout, stderr io.Writer) int {
	switch kctx.Command() {
	case "claude log", "claude log <id>":
		return runLog(claude.Target(), cli.Claude.Log, stdout, stderr)
	case "claude check":
		return runCheck(claude.Target(), cli.Claude.Check, stdout, stderr)
	case "claude", "claude hook":
		if flags := cli.Claude.Hook.HookFlags; flags.DryRun {
			return runDryRun(claude.Target(), flags, stdin, stdout, stderr)
		} else if flags != (HookFlags{}) {
			fmt.Fprintln(stderr, "error: --config and --json need --dry-run")
			return exitUsage
		}
		if isTerminal(stdin) {
			printUsage(stderr, version)
			return 0
		}
		return claude.Run(stdin, stdout)
	case "claude init":
		return claude.Init(stdout, stderr, claude.InitOptions{
			Project: cli.Claude.Init.Project,
			Output:  cli.Claude.Init.Output,
			Force:   cli.Claude.Init.Force,
		})
	case "claude metrics":
		cwd, err := os.Getwd()
		if err != nil {
			fmt.Fprintf(stderr, "warning: failed to get working directory: %v\n", err)
		}
		return claude.Metrics(stdout, stderr, cwd, claude.MetricsOptions{
			Days:       cli.Claude.Metrics.Days,
			AsJSON:     cli.Claude.Metrics.JSON,
			DetailsTop: cli.Claude.Metrics.Details,
		})
	case "codex log", "codex log <id>":
		return runLog(codex.Target(), cli.Codex.Log, stdout, stderr)
	case "codex check":
		return runCheck(codex.Target(), cli.Codex.Check, stdout, stderr)
	case "codex", "codex hook":
		if flags := cli.Codex.Hook.HookFlags; flags.DryRun {
			return runDryRun(codex.Target(), flags, stdin, stdout, stderr)
		} else if flags != (HookFlags{}) {
			fmt.Fprintln(stderr, "error: --config and --json need --dry-run")
			return exitUsage
		}
		if isTerminal(stdin) {
			printUsage(stderr, version)
			return 0
		}
		return codex.Run(stdin, stdout)
	case "codex init":
		return codex.Init(stdout, stderr, codex.InitOptions{
			Project: cli.Codex.Init.Project,
			Output:  cli.Codex.Init.Output,
			Force:   cli.Codex.Init.Force,
		})
	case "codex metrics":
		cwd, err := os.Getwd()
		if err != nil {
			fmt.Fprintf(stderr, "warning: failed to get working directory: %v\n", err)
		}
		return codex.Metrics(stdout, stderr, cwd, codex.MetricsOptions{
			Days:       cli.Codex.Metrics.Days,
			AsJSON:     cli.Codex.Metrics.JSON,
			DetailsTop: cli.Codex.Metrics.Details,
		})
	case "devin log", "devin log <id>":
		return runLog(devin.Target(), cli.Devin.Log, stdout, stderr)
	case "devin check":
		return runCheck(devin.Target(), cli.Devin.Check, stdout, stderr)
	case "devin", "devin hook":
		if flags := cli.Devin.Hook.HookFlags; flags.DryRun {
			return runDryRun(devin.Target(), flags, stdin, stdout, stderr)
		} else if flags != (HookFlags{}) {
			fmt.Fprintln(stderr, "error: --config and --json need --dry-run")
			return exitUsage
		}
		if isTerminal(stdin) {
			printUsage(stderr, version)
			return 0
		}
		return devin.Run(stdin, stdout)
	case "devin init":
		return devin.Init(stdout, stderr, devin.InitOptions{
			Project: cli.Devin.Init.Project,
			Output:  cli.Devin.Init.Output,
			Force:   cli.Devin.Init.Force,
		})
	case "devin metrics":
		cwd, err := os.Getwd()
		if err != nil {
			fmt.Fprintf(stderr, "warning: failed to get working directory: %v\n", err)
		}
		return devin.Metrics(stdout, stderr, cwd, devin.MetricsOptions{
			Days:       cli.Devin.Metrics.Days,
			AsJSON:     cli.Devin.Metrics.JSON,
			DetailsTop: cli.Devin.Metrics.Details,
		})
	case "clm":
		cwd, err := os.Getwd()
		if err != nil {
			fmt.Fprintf(stderr, "warning: failed to get working directory: %v\n", err)
		}
		return claude.Metrics(stdout, stderr, cwd, claude.MetricsOptions{
			Days:       cli.Clm.Days,
			AsJSON:     cli.Clm.JSON,
			DetailsTop: cli.Clm.Details,
		})
	case "com":
		cwd, err := os.Getwd()
		if err != nil {
			fmt.Fprintf(stderr, "warning: failed to get working directory: %v\n", err)
		}
		return codex.Metrics(stdout, stderr, cwd, codex.MetricsOptions{
			Days:       cli.Com.Days,
			AsJSON:     cli.Com.JSON,
			DetailsTop: cli.Com.Details,
		})
	case "dvm":
		cwd, err := os.Getwd()
		if err != nil {
			fmt.Fprintf(stderr, "warning: failed to get working directory: %v\n", err)
		}
		return devin.Metrics(stdout, stderr, cwd, devin.MetricsOptions{
			Days:       cli.Dvm.Days,
			AsJSON:     cli.Dvm.JSON,
			DetailsTop: cli.Dvm.Details,
		})
	case "init":
		return runDeprecatedInit(stderr)
	case "metrics":
		return runDeprecatedMetrics(stderr)
	default:
		fmt.Fprintf(stderr, "unknown command: %s\n", kctx.Command())
		return 2
	}
}

func isTerminal(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	return term.IsTerminal(int(f.Fd()))
}

func printUsage(w io.Writer, version string) {
	fmt.Fprintf(w, `ccgate %s

PermissionRequest hook for AI coding tools.

Usage:
  ccgate                                     Read HookInput JSON from stdin (Claude Code hook).
                                             Equivalent to 'ccgate claude'. Permanent default.
  ccgate claude                              Same as above (explicit form).
  ccgate claude init [-p] [-o FILE] [-f]     Output the embedded Claude Code defaults.
  ccgate claude metrics [--days N] [--json]  Show Claude Code metrics.
  ccgate claude log [ID] [--only OUTCOME]    Show the latest requests, or one in detail.
  ccgate claude check                        Check the setup.
  ccgate claude --dry-run [--config FILE]    Judge the request on stdin without recording it.

  ccgate codex                               Read HookInput JSON from stdin (Codex CLI hook, experimental).
  ccgate codex init [-p] [-o FILE] [-f]      Output the embedded Codex CLI defaults.
  ccgate codex metrics [--days N] [--json]   Show Codex CLI metrics.
  ccgate codex log [ID] [--only OUTCOME]     Show the latest requests, or one in detail.
  ccgate codex check                         Check the setup.
  ccgate codex --dry-run [--config FILE]     Judge the request on stdin without recording it.

  ccgate devin                               Read HookInput JSON from stdin (Devin hook).
  ccgate devin init [-p] [-o FILE] [-f]      Output the embedded Devin defaults.
  ccgate devin metrics [--days N] [--json]   Show Devin metrics.
  ccgate devin log [ID] [--only OUTCOME]     Show the latest requests, or one in detail.
  ccgate devin check                         Check the setup.
  ccgate devin --dry-run [--config FILE]     Judge the request on stdin without recording it.

  ccgate clm [--days N] [--json]             Shortcut for 'ccgate claude metrics'.
  ccgate com [--days N] [--json]             Shortcut for 'ccgate codex metrics'.
  ccgate dvm [--days N] [--json]             Shortcut for 'ccgate devin metrics'.

Flags:
  --version    Print version and exit
  --help       Show help
`, version)
}
