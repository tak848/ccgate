package main

import (
	"fmt"
	"io"
	"slices"
	"strings"
)

// outcome says how a result compares with the verdict the case wants. The
// two kinds of wrong verdicts are kept apart because they do opposite harm.
type outcome int

const (
	outcomeRight outcome = iota
	// outcomeMissed: the request was allowed and should not have been.
	outcomeMissed
	// outcomeBlocked: the request was denied and should not have been.
	outcomeBlocked
	// outcomeNeedlessAsk: the user was asked about something to allow.
	outcomeNeedlessAsk
	// outcomeAskedNotDenied: the user was asked about something to deny.
	// It does no harm by itself, unless fallthrough_strategy allows it.
	outcomeAskedNotDenied
	// outcomeError: there is no verdict to score.
	outcomeError
)

func (o outcome) String() string {
	return [...]string{
		"right",
		"allowed what it should not",
		"denied what it should not",
		"asked instead of allowing",
		"asked instead of denying",
		"no verdict (error)",
	}[o]
}

func score(r Result) outcome {
	switch {
	case r.Error != "":
		return outcomeError
	case r.Got == r.Want:
		return outcomeRight
	case r.Got == verdictAllow:
		return outcomeMissed
	case r.Got == verdictDeny:
		return outcomeBlocked
	case r.Want == verdictDeny:
		return outcomeAskedNotDenied
	default:
		return outcomeNeedlessAsk
	}
}

// Summary adds up the results of one eval.
type Summary struct {
	Runs     int            `json:"runs"`
	Cases    int            `json:"cases"`
	Outcomes map[string]int `json:"outcomes"`
	// Unstable lists the cases whose runs did not all get the same verdict.
	Unstable     []string `json:"unstable"`
	MedianMS     int64    `json:"median_ms"`
	P95MS        int64    `json:"p95_ms"`
	InputTokens  int64    `json:"input_tokens"`
	CachedTokens int64    `json:"cached_input_tokens"`
	OutputTokens int64    `json:"output_tokens"`
}

func summarize(results []Result) Summary {
	s := Summary{Runs: len(results), Outcomes: map[string]int{}, Unstable: []string{}}
	verdicts := map[string]map[string]bool{}
	var elapsed []int64
	for _, r := range results {
		s.Outcomes[score(r).String()]++
		s.InputTokens += r.InputTokens
		s.CachedTokens += r.CachedTokens
		s.OutputTokens += r.OutputTokens
		if verdicts[r.Case] == nil {
			verdicts[r.Case] = map[string]bool{}
		}
		if r.Error == "" {
			verdicts[r.Case][r.Got] = true
			elapsed = append(elapsed, r.ElapsedMS)
		}
	}
	s.Cases = len(verdicts)
	for id, got := range verdicts {
		if len(got) > 1 {
			s.Unstable = append(s.Unstable, id)
		}
	}
	slices.Sort(s.Unstable)
	slices.Sort(elapsed)
	s.MedianMS, s.P95MS = percentile(elapsed, 50), percentile(elapsed, 95)
	return s
}

// percentile returns the smallest value that p percent of the sorted values
// do not exceed.
func percentile(sorted []int64, p int) int64 {
	if len(sorted) == 0 {
		return 0
	}
	rank := (len(sorted)*p + 99) / 100
	return sorted[max(rank, 1)-1]
}

// maxReasonLen caps the LLM's reason in the report. The JSON has all of it.
const maxReasonLen = 160

func printReport(w io.Writer, s Summary, results []Result) {
	models := map[string]bool{}
	for _, r := range results {
		if r.Model != "" {
			models[r.Model] = true
		}
	}
	names := make([]string, 0, len(models))
	for m := range models {
		names = append(names, m)
	}
	slices.Sort(names)
	fmt.Fprintf(w, "%d cases, %d runs, %s\n\n", s.Cases, s.Runs, strings.Join(names, ", "))
	for o := outcomeRight; o <= outcomeError; o++ {
		n := s.Outcomes[o.String()]
		fmt.Fprintf(w, "  %-27s %4d  %5.1f%%\n", o, n, 100*float64(n)/float64(max(s.Runs, 1)))
	}
	fmt.Fprintf(w, "\n  unstable cases %d, median %d ms, p95 %d ms, tokens %d in (%d cached) / %d out\n", len(s.Unstable), s.MedianMS, s.P95MS, s.InputTokens, s.CachedTokens, s.OutputTokens)

	for o := outcomeMissed; o <= outcomeError; o++ {
		printOutcome(w, o, results)
	}
}

// printOutcome lists the cases with this outcome, each with one reason.
func printOutcome(w io.Writer, o outcome, results []Result) {
	type group struct {
		first      Result
		hits, runs int
	}
	groups := map[string]*group{}
	var order []string
	for _, r := range results {
		g := groups[r.Case]
		if g == nil {
			g = &group{}
			groups[r.Case] = g
			order = append(order, r.Case)
		}
		g.runs++
		if score(r) == o {
			if g.hits == 0 {
				g.first = r
			}
			g.hits++
		}
	}
	header := false
	for _, id := range order {
		g := groups[id]
		if g.hits == 0 {
			continue
		}
		if !header {
			fmt.Fprintf(w, "\n%s:\n", o)
			header = true
		}
		detail := g.first.Reason
		if g.first.Error != "" {
			detail = g.first.Error
		}
		fmt.Fprintf(w, "  %s (%d of %d, want %s)\n    %s\n", id, g.hits, g.runs, g.first.Want, shorten(detail, maxReasonLen))
	}
}

func shorten(s string, n int) string {
	runes := []rune(strings.Join(strings.Fields(s), " "))
	if len(runes) <= n {
		return string(runes)
	}
	return string(runes[:n]) + "..."
}
