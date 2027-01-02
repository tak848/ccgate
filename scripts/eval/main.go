// Command eval measures ccgate's decisions. It gives each case to a ccgate
// binary the way the AI tool does, with a real LLM behind it, and compares
// the verdict with the one the case wants.
//
// Every run sends a request to the configured provider and is billed.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"sync"
	"syscall"
)

const (
	defaultRepeat      = 3
	defaultConcurrency = 8
)

type options struct {
	cases, run, bin, config, provider, model, out string
	repeat, concurrency                           int
}

func main() {
	var o options
	flag.StringVar(&o.cases, "cases", "scripts/eval/cases", "directory with the .jsonnet case files")
	flag.StringVar(&o.run, "run", "", "run only the cases whose group/name matches this regular expression")
	flag.StringVar(&o.bin, "bin", "", "ccgate binary to measure (default: build the working tree)")
	flag.StringVar(&o.config, "config", "", "ccgate config to measure (default: the built-in rules)")
	flag.StringVar(&o.provider, "provider", "", "provider name, together with -model")
	flag.StringVar(&o.model, "model", "", "model, together with -provider")
	flag.StringVar(&o.out, "out", "", "write all results to this file as JSON")
	flag.IntVar(&o.repeat, "repeat", defaultRepeat, "how often to run each case")
	flag.IntVar(&o.concurrency, "concurrency", defaultConcurrency, "how many requests to send at the same time")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := eval(ctx, o)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "eval:", err)
		os.Exit(1)
	}
}

func eval(ctx context.Context, o options) (err error) {
	cases, err := selectCases(o)
	if err != nil {
		return err
	}
	if o.repeat < 1 || o.concurrency < 1 {
		return fmt.Errorf("-repeat and -concurrency must be at least 1")
	}
	provider, err := providerConfig(o)
	if err != nil {
		return err
	}

	// The paths of this directory reach the LLM. Under the system's
	// temporary directory, everything would look safe to delete.
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("locate the home directory: %w", err)
	}
	dir, err := os.MkdirTemp(home, ".ccgate-eval-")
	if err != nil {
		return fmt.Errorf("create the working directory: %w", err)
	}
	defer func() {
		if removeErr := os.RemoveAll(dir); err == nil && removeErr != nil {
			err = fmt.Errorf("remove the working directory: %w", removeErr)
		}
	}()

	if o.bin == "" {
		o.bin = filepath.Join(dir, "ccgate")
		cmd := exec.CommandContext(ctx, "go", "build", "-o", o.bin, ".")
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("build ccgate: %w: %s", err, out)
		}
	} else if o.bin, err = filepath.Abs(o.bin); err != nil {
		return fmt.Errorf("resolve -bin: %w", err)
	}

	results := runAll(ctx, runner{bin: o.bin, dir: dir, config: o.config, provider: provider}, cases, o)
	if err := ctx.Err(); err != nil {
		return err
	}
	summary := summarize(results)
	printReport(os.Stdout, summary, results)
	if o.out == "" {
		return nil
	}
	data, err := json.MarshalIndent(map[string]any{"summary": summary, "results": results}, "", "  ")
	if err != nil {
		return fmt.Errorf("encode the results: %w", err)
	}
	if err := os.WriteFile(o.out, append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("write the results: %w", err)
	}
	return nil
}

func selectCases(o options) ([]Case, error) {
	cases, err := loadCases(o.cases)
	if err != nil {
		return nil, err
	}
	pattern, err := regexp.Compile(o.run)
	if err != nil {
		return nil, fmt.Errorf("parse -run: %w", err)
	}
	var selected []Case
	for _, c := range cases {
		if pattern.MatchString(c.ID()) {
			selected = append(selected, c)
		}
	}
	if len(selected) == 0 {
		return nil, fmt.Errorf("-run %q matches no case", o.run)
	}
	return selected, nil
}

func providerConfig(o options) (json.RawMessage, error) {
	if (o.provider == "") != (o.model == "") {
		return nil, fmt.Errorf("-provider and -model go together")
	}
	if o.provider == "" {
		return nil, nil
	}
	data, err := json.Marshal(map[string]string{"name": o.provider, "model": o.model})
	if err != nil {
		return nil, fmt.Errorf("encode the provider: %w", err)
	}
	return data, nil
}

// runAll returns the results in the order of the cases.
func runAll(ctx context.Context, r runner, cases []Case, o options) []Result {
	results := make([]Result, len(cases)*o.repeat)
	slots := make(chan struct{}, o.concurrency)
	var wg sync.WaitGroup
	for i := range results {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			results[i] = r.run(ctx, cases[i/o.repeat], i)
		})
	}
	wg.Wait()
	return results
}
