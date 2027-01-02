package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/tak848/ccgate/internal/inspect"
	"github.com/tak848/ccgate/internal/runner"
)

// HookFlags are the flags of the hook commands. The AI tools pass none.
type HookFlags struct {
	DryRun bool   `help:"Judge the request on stdin and print the outcome. Answers nothing and records nothing." name:"dry-run"`
	Config string `help:"With --dry-run: use FILE in place of the global config."                                 type:"existingfile" placeholder:"FILE"`
	JSON   bool   `help:"With --dry-run: print JSON."                                                             name:"json"`
}

// LogCmd backs `ccgate <target> log`.
type LogCmd struct {
	ID    string `arg:"" optional:"" help:"Show one request. The start of the ID is enough."`
	Limit int    `default:"20" short:"n" help:"Show the latest N requests."`
	Only  string `enum:",allow,deny,ask,error" default:"" help:"Show only one outcome: allow, deny, ask, or error."`
	Input bool   `help:"With an ID: print the request as the hook got it, for --dry-run."`
	JSON  bool   `help:"Output as JSON." name:"json"`
}

// CheckCmd backs `ccgate <target> check`.
type CheckCmd struct {
	JSON bool `help:"Output as JSON." name:"json"`
}

// Exit codes of the commands that are not the hook.
const (
	exitFailure = 1
	exitUsage   = 2
)

func runDryRun(t runner.Target, f HookFlags, stdin io.Reader, stdout, stderr io.Writer) int {
	return inspectWith(stderr, func(ctx context.Context, cwd string) error {
		return inspect.DryRun(ctx, stdin, stdout, t, cwd, inspect.DryRunOptions{Config: f.Config, AsJSON: f.JSON})
	})
}

func runLog(t runner.Target, c LogCmd, stdout, stderr io.Writer) int {
	if c.Input && c.ID == "" {
		fmt.Fprintln(stderr, "error: --input needs an ID")
		return exitUsage
	}
	return inspectWith(stderr, func(_ context.Context, cwd string) error {
		return inspect.Log(stdout, stderr, t, cwd, inspect.LogOptions{ID: c.ID, Limit: c.Limit, Only: c.Only, AsJSON: c.JSON, Input: c.Input})
	})
}

func runCheck(t runner.Target, c CheckCmd, stdout, stderr io.Writer) int {
	return inspectWith(stderr, func(ctx context.Context, cwd string) error {
		return inspect.Check(ctx, stdout, t, cwd, c.JSON)
	})
}

// inspectWith runs the command and keeps the log off the terminal, except
// for warnings.
func inspectWith(stderr io.Writer, run func(ctx context.Context, cwd string) error) int {
	slog.SetDefault(slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelWarn})))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(stderr, "error: get the working directory: %v\n", err)
		return exitFailure
	}
	if err := run(ctx, cwd); err != nil {
		if !errors.Is(err, inspect.ErrCheckFailed) {
			fmt.Fprintf(stderr, "error: %v\n", err)
		}
		return exitFailure
	}
	return 0
}
