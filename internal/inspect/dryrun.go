package inspect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/tak848/ccgate/internal/config"
	"github.com/tak848/ccgate/internal/runner"
)

// DryRunOptions says how DryRun judges.
type DryRunOptions struct {
	// Config is used in place of the global config.
	Config string
	AsJSON bool
}

// DryRun judges the request on stdin and prints the outcome for a reader.
// It neither answers the AI tool nor records anything.
func DryRun(ctx context.Context, stdin io.Reader, stdout io.Writer, t runner.Target, cwd string, o DryRunOptions) error {
	var in runner.HookInput
	if err := json.NewDecoder(stdin).Decode(&in); err != nil {
		return fmt.Errorf("read the request from stdin: %w", err)
	}
	if in.ToolName == "" {
		return errors.New("the request on stdin has no tool_name")
	}
	if in.Cwd == "" {
		in.Cwd = cwd
	}
	opts, err := t.LoadOptions()
	if err != nil {
		return err
	}
	if o.Config != "" {
		opts.GlobalConfigPath = o.Config
	}
	lr, err := config.Load(opts, in.Cwd)
	if err != nil {
		return fmt.Errorf("load the config: %w", err)
	}

	e := t.Judge(ctx, lr, in)
	d := detail{Entry: e, Outcome: outcomeOf(e), Explanation: explain(e)}
	if o.AsJSON {
		if err := writeJSON(stdout, d); err != nil {
			return err
		}
	} else {
		fmt.Fprintln(stdout, d.Outcome)
		for _, line := range []struct{ name, value string }{
			{"why", d.Explanation}, {"reason", e.Reason}, {"user said", e.UserRequest}, {"message", e.DenyMessage},
		} {
			if line.value != "" {
				fmt.Fprintf(stdout, "%-10s %s\n", line.name, line.value)
			}
		}
	}
	if e.Error != "" {
		return errors.New(e.Error)
	}
	return nil
}
