package metrics

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/tak848/ccgate/internal/llm"
)

// DefaultReportDays is the default number of days for metrics reports.
const DefaultReportDays = 7

// defaultDetailsTop is the default number of rows shown in the
// "Top fallthrough/deny commands" sections.
const defaultDetailsTop = 10

// maxDisplayToolInput caps the rune length of tool_input displayed in
// the TTY details sections. Aggregation keys use the full raw value;
// this limit only affects what is printed.
const maxDisplayToolInput = 200

// noInputPlaceholder is the TTY-only sentinel rendered for entries whose
// ToolInput is entirely empty. JSON output keeps the empty object instead.
const noInputPlaceholder = "(no input)"

// Only fallthroughs with llm.FallthroughKindLLM are promotable via
// permission rule additions; the other kinds indicate runtime-mode or
// configuration conditions and are excluded from the top section.

// ReportOptions controls how the report is generated.
//
// DetailsTop semantics:
//   - == 0: both fallthrough/deny detail sections are suppressed.
//   - < 0:  falls back to defaultDetailsTop (10) as an internal safety net.
//   - > 0:  the top N rows are shown in each section.
//
// The Go zero value (0) is "suppress", not "use default", which differs
// from how the kong CLI flag defaults to 10. Programmatic callers that
// want the default behavior must set DetailsTop explicitly (e.g. 10).
type ReportOptions struct {
	Days       int
	AsJSON     bool
	DetailsTop int
}

// DailySummary aggregates metrics for a single calendar day.
//
// AutomationRate is (Allow+Deny)/Total. Total counts every entry on the
// day including errors, so error bursts drag the rate down rather than up.
//
// ForcedAllow / ForcedDeny count entries where fallthrough_strategy
// converted an LLM fallthrough into an allow / deny respectively. They are
// reported as two separate numbers because their risk profile is opposite:
// ForcedAllow auto-approves an uncertain operation (riskier), ForcedDeny
// auto-refuses one (safer). Both are subsets of Allow / Deny and are
// therefore ALSO counted in AutomationRate — a high rate combined with a
// non-trivial ForcedAllow/ForcedDeny does not mean the LLM was confident
// about those operations; check the F.Allow / F.Deny columns separately.
type DailySummary struct {
	Date              string  `json:"date"`
	Total             int     `json:"total"`
	Allow             int     `json:"allow"`
	Deny              int     `json:"deny"`
	Fallthrough       int     `json:"fallthrough"`
	ForcedAllow       int     `json:"forced_allow"`
	ForcedDeny        int     `json:"forced_deny"`
	Errors            int     `json:"errors"`
	AutomationRate    float64 `json:"automation_rate"`
	AvgElapsedMS      float64 `json:"avg_elapsed_ms"`
	TotalInputTokens  int64   `json:"total_input_tokens"`
	TotalOutputTokens int64   `json:"total_output_tokens"`
}

// ToolSummary aggregates metrics per tool.
//
// ForcedAllow / ForcedDeny mirror the same fields on DailySummary so per-tool
// inspection can tell whether a high deny count comes from rule-driven denies
// or from fallthrough_strategy=deny overriding LLM uncertainty.
type ToolSummary struct {
	ToolName    string `json:"tool"`
	Total       int    `json:"total"`
	Allow       int    `json:"allow"`
	Deny        int    `json:"deny"`
	Fallthrough int    `json:"fallthrough"`
	ForcedAllow int    `json:"forced_allow"`
	ForcedDeny  int    `json:"forced_deny"`
}

// Outcomes splits the counted entries into groups that do not overlap and
// add up to Total. The Allow / Deny / Fallthrough columns cannot answer
// "how often was the LLM unsure", because fallthrough_strategy moves those
// entries into Allow or Deny.
type Outcomes struct {
	Total    int            `json:"total"`
	LLMAllow int            `json:"llm_allow"`
	LLMDeny  int            `json:"llm_deny"`
	Unsure   UnsureOutcomes `json:"llm_unsure"`
	// NotJudged counts the entries without an LLM verdict (missing
	// credentials, bypassPermissions, ...), by FallthroughKind.
	NotJudged       int            `json:"not_judged"`
	NotJudgedByKind map[string]int `json:"not_judged_by_kind,omitempty"`
	Errors          int            `json:"errors"`
}

// UnsureOutcomes says what happened to the requests for which the LLM
// returned fallthrough. The last three fields add up to Total.
type UnsureOutcomes struct {
	Total          int `json:"total"`
	AutoAllowed    int `json:"auto_allowed"`
	AutoDenied     int `json:"auto_denied"`
	PassedUpstream int `json:"passed_upstream"`
}

// unknownKind labels entries that have no verdict and no FallthroughKind.
const unknownKind = "unknown"

func (o *Outcomes) add(e Entry) {
	o.Total++
	switch {
	case e.Decision == "error" || e.Error != "":
		o.Errors++
	case e.FallthroughKind == llm.FallthroughKindLLM:
		o.Unsure.Total++
		switch e.Decision {
		case "allow":
			o.Unsure.AutoAllowed++
		case "deny":
			o.Unsure.AutoDenied++
		default:
			o.Unsure.PassedUpstream++
		}
	case e.Decision == "allow":
		o.LLMAllow++
	case e.Decision == "deny":
		o.LLMDeny++
	default:
		o.NotJudged++
		if o.NotJudgedByKind == nil {
			o.NotJudgedByKind = make(map[string]int)
		}
		o.NotJudgedByKind[cmp.Or(e.FallthroughKind, unknownKind)]++
	}
}

// ToolInputSummary aggregates entries sharing the same tool name and
// structured tool_input. Used for "Top fallthrough commands" / "Top deny
// commands" sections. ToolInput is emitted verbatim (no omitempty) so
// consumers can distinguish "all fields empty" from "a literal (no input)".
//
// ForcedAllow / ForcedDeny are the part of Count that fallthrough_strategy
// decided, so a row in FallthroughTop does not read as Count prompts.
type ToolInputSummary struct {
	ToolName    string          `json:"tool"`
	ToolInput   ToolInputFields `json:"tool_input"`
	Count       int             `json:"count"`
	ForcedAllow int             `json:"forced_allow"`
	ForcedDeny  int             `json:"forced_deny"`
}

// FullReport is the complete metrics report.
//
// AutomationRate is computed across all entries in the range.
// FallthroughTop is restricted to entries whose FallthroughKind is "llm"
// (both natural fallthroughs and forced allow/deny that started life as
// an LLM fallthrough), because both are signals that a permission rule
// could remove the LLM round-trip.
// DenyTop excludes forced denies — those stem from LLM uncertainty and
// belong in FallthroughTop, not the "rule-driven deny" surface.
type FullReport struct {
	Period    string `json:"period"`
	DataRange string `json:"data_range,omitempty"`
	// PossiblyIncomplete is true when entries of the period may have been
	// rotated out of the files.
	PossiblyIncomplete bool `json:"possibly_incomplete"`
	// Outcomes covers every entry in the period.
	Outcomes       Outcomes           `json:"outcomes"`
	AutomationRate float64            `json:"automation_rate"`
	Daily          []DailySummary     `json:"daily"`
	Tools          []ToolSummary      `json:"tools"`
	FallthroughTop []ToolInputSummary `json:"fallthrough_top"`
	DenyTop        []ToolInputSummary `json:"deny_top"`
	// CredentialFailures aggregates entries with
	// FallthroughKind=credential_unavailable by (source, reason)
	// pairs. We deliberately do NOT mix these into FallthroughTop
	// because tool_input is irrelevant — every fire that loses its
	// credential carries the same (source, reason) regardless of
	// which tool the user happened to invoke. Sorted descending by
	// Count with deterministic tiebreaks.
	CredentialFailures []CredentialFailureSummary `json:"credential_failures,omitempty"`
}

// CredentialFailureSummary is one row of the new "Credential failures"
// section in the report. Source / Reason use the same vocabulary as
// the keystore (`exec`/`file`/`cache`/`lock` and the secret-free
// reason classifier defined in internal/keystore.Reason).
type CredentialFailureSummary struct {
	Source string `json:"source"`
	Reason string `json:"reason"`
	Count  int    `json:"count"`
}

// PrintReport reads metrics from one or more files and prints a
// combined report to w. Each path is read in order; missing files are
// silently skipped (so callers can pass legacy paths as fallbacks).
// Both `<path>` and `<path>.1` (rotated) are read for every entry.
func PrintReport(w io.Writer, paths []string, opts ReportOptions) error {
	report, err := buildReport(paths, opts)
	if err != nil {
		return err
	}

	if opts.AsJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(report)
	}

	printTable(w, report)
	return nil
}

func buildReport(paths []string, opts ReportOptions) (FullReport, error) {
	if opts.Days <= 0 {
		opts.Days = DefaultReportDays
	}
	// Normalize DetailsTop: negative falls back to default, zero/positive kept as-is.
	detailsTop := opts.DetailsTop
	if detailsTop < 0 {
		detailsTop = defaultDetailsTop
	}

	// Use local timezone for day boundaries (cutoff and daily grouping).
	now := time.Now()
	cutoff := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).AddDate(0, 0, -opts.Days+1)

	entries, possiblyIncomplete, err := readEntries(paths, cutoff)
	if err != nil {
		return FullReport{}, err
	}

	report := aggregate(entries, opts.Days, detailsTop)
	report.PossiblyIncomplete = possiblyIncomplete
	return report, nil
}

// readEntries returns the entries since cutoff, and whether some may be
// missing. Rotation keeps one old file and drops the one before it, so
// entries can only be missing when a rotated file exists and even the
// oldest entry left for that path is newer than cutoff.
func readEntries(paths []string, cutoff time.Time) ([]Entry, bool, error) {
	var entries []Entry
	possiblyIncomplete := false

	for _, path := range paths {
		rotated, err := readEntriesFromFile(path+".1", cutoff)
		if err != nil {
			return nil, false, err
		}
		current, err := readEntriesFromFile(path, cutoff)
		if err != nil {
			return nil, false, err
		}
		entries = append(entries, rotated.entries...)
		entries = append(entries, current.entries...)
		if rotated.exists && !rotated.reachesCutoff && !current.reachesCutoff {
			possiblyIncomplete = true
		}
	}

	return entries, possiblyIncomplete, nil
}

// fileEntries is what readEntriesFromFile found in one file.
type fileEntries struct {
	entries []Entry
	exists  bool
	// reachesCutoff is true when the file also holds entries from before
	// the cutoff.
	reachesCutoff bool
}

func readEntriesFromFile(path string, cutoff time.Time) (fileEntries, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fileEntries{}, nil
		}
		return fileEntries{}, fmt.Errorf("open %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	result := fileEntries{exists: true}
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var e Entry
		if err := json.Unmarshal(line, &e); err != nil {
			slog.Warn("metrics: skipping malformed entry", "error", err)
			continue
		}
		if e.Timestamp.Before(cutoff) {
			result.reachesCutoff = true
			continue
		}
		result.entries = append(result.entries, e)
	}
	if err := scanner.Err(); err != nil {
		return fileEntries{}, fmt.Errorf("scanning %s: %w", path, err)
	}
	return result, nil
}

type aggKey struct {
	Tool  string
	Input ToolInputFields
}

type credKey struct {
	Source string
	Reason string
}

func aggregate(entries []Entry, days int, detailsTop int) FullReport {
	dailyMap := make(map[string]*DailySummary)
	toolMap := make(map[string]*ToolSummary)
	fallthroughMap := make(map[aggKey]*ToolInputSummary)
	denyMap := make(map[aggKey]*ToolInputSummary)
	credMap := make(map[credKey]int)

	var minTS, maxTS time.Time
	loc := time.Now().Location()
	var totalAll, totalAllowDeny int
	var outcomes Outcomes
	for _, e := range entries {
		// user_interaction fallthrough (ExitPlanMode / AskUserQuestion) is a
		// hard-coded tool-name skip where ccgate contributed no decision. The
		// entry is still kept in the raw log for audit, but excluded from
		// every aggregate so it cannot pollute automation_rate, the Fall
		// column, or tool totals.
		if e.FallthroughKind == llm.FallthroughKindUserInteraction {
			continue
		}
		if minTS.IsZero() || e.Timestamp.Before(minTS) {
			minTS = e.Timestamp
		}
		if maxTS.IsZero() || e.Timestamp.After(maxTS) {
			maxTS = e.Timestamp
		}
		dateKey := e.Timestamp.In(loc).Format("2006-01-02")

		ds, ok := dailyMap[dateKey]
		if !ok {
			ds = &DailySummary{Date: dateKey}
			dailyMap[dateKey] = ds
		}
		ds.Total++
		totalAll++
		outcomes.add(e)
		ds.TotalInputTokens += e.InputTokens
		ds.TotalOutputTokens += e.OutputTokens
		ds.AvgElapsedMS += float64(e.ElapsedMS)

		switch e.Decision {
		case "allow":
			ds.Allow++
			totalAllowDeny++
		case "deny":
			ds.Deny++
			totalAllowDeny++
		case "fallthrough":
			ds.Fallthrough++
		}
		if e.Forced {
			switch e.Decision {
			case "allow":
				ds.ForcedAllow++
			case "deny":
				ds.ForcedDeny++
			}
		}
		if e.Error != "" {
			ds.Errors++
		}

		ts, ok := toolMap[e.ToolName]
		if !ok {
			ts = &ToolSummary{ToolName: e.ToolName}
			toolMap[e.ToolName] = ts
		}
		ts.Total++
		switch e.Decision {
		case "allow":
			ts.Allow++
		case "deny":
			ts.Deny++
		case "fallthrough":
			ts.Fallthrough++
		}
		if e.Forced {
			switch e.Decision {
			case "allow":
				ts.ForcedAllow++
			case "deny":
				ts.ForcedDeny++
			}
		}

		// Top fallthrough commands: anything driven by LLM uncertainty.
		// Includes natural fallthroughs (Decision="fallthrough", ft_kind="llm")
		// AND forced allow/deny that started as an LLM fallthrough
		// (Decision="allow"|"deny", ft_kind="llm", Forced=true). Both share
		// the same root cause and the same remediation — adding a permission
		// rule would let ccgate skip the LLM round-trip entirely.
		if e.FallthroughKind == llm.FallthroughKindLLM {
			bumpToolInputSummary(fallthroughMap, e)
		}
		// Top deny commands: only "rule-driven" denies (LLM was confident
		// or a deny rule matched). Forced denies belong in the fallthrough
		// section above, not here.
		if e.Decision == "deny" && !e.Forced {
			bumpToolInputSummary(denyMap, e)
		}
		// Credential failures: independent of tool_input. The same
		// (source, reason) appears across every tool the user happens
		// to invoke during the outage, so aggregating by tool would
		// drown the signal. We log a stand-in `(unknown)` source for
		// older entries that pre-date the credential_source field so
		// historical data isn't silently dropped.
		if e.FallthroughKind == llm.FallthroughKindCredentialUnavailable {
			source := e.CredentialSource
			if source == "" {
				source = "(unknown)"
			}
			credMap[credKey{Source: source, Reason: e.Reason}]++
		}
	}

	daily := make([]DailySummary, 0, len(dailyMap))
	for _, ds := range dailyMap {
		if ds.Total > 0 {
			ds.AvgElapsedMS = ds.AvgElapsedMS / float64(ds.Total)
			ds.AutomationRate = float64(ds.Allow+ds.Deny) / float64(ds.Total)
		}
		daily = append(daily, *ds)
	}
	sort.Slice(daily, func(i, j int) bool {
		return daily[i].Date > daily[j].Date
	})

	tools := make([]ToolSummary, 0, len(toolMap))
	for _, ts := range toolMap {
		tools = append(tools, *ts)
	}
	sort.Slice(tools, func(i, j int) bool {
		if tools[i].Total != tools[j].Total {
			return tools[i].Total > tools[j].Total
		}
		return tools[i].ToolName < tools[j].ToolName
	})

	fallthroughTop := rankToolInputSummaries(fallthroughMap, detailsTop)
	denyTop := rankToolInputSummaries(denyMap, detailsTop)
	credentialFailures := rankCredentialFailures(credMap)

	var overallRate float64
	if totalAll > 0 {
		overallRate = float64(totalAllowDeny) / float64(totalAll)
	}

	var dataRange string
	if !minTS.IsZero() && !maxTS.IsZero() {
		dataRange = fmt.Sprintf("%s ~ %s",
			minTS.In(loc).Format("2006-01-02"),
			maxTS.In(loc).Format("2006-01-02"))
	}

	return FullReport{
		Period:             fmt.Sprintf("last %d days", days),
		DataRange:          dataRange,
		Outcomes:           outcomes,
		AutomationRate:     overallRate,
		Daily:              daily,
		Tools:              tools,
		FallthroughTop:     fallthroughTop,
		DenyTop:            denyTop,
		CredentialFailures: credentialFailures,
	}
}

// rankCredentialFailures sorts the (source, reason) pairs descending
// by Count with deterministic ties so JSON / TTY output is stable
// across runs and CI. Returns an empty slice when there is nothing
// to report so callers can branch on len() == 0 cleanly.
func rankCredentialFailures(m map[credKey]int) []CredentialFailureSummary {
	if len(m) == 0 {
		return nil
	}
	out := make([]CredentialFailureSummary, 0, len(m))
	for k, count := range m {
		out = append(out, CredentialFailureSummary{Source: k.Source, Reason: k.Reason, Count: count})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		if out[i].Source != out[j].Source {
			return out[i].Source < out[j].Source
		}
		return out[i].Reason < out[j].Reason
	})
	return out
}

func bumpToolInputSummary(m map[aggKey]*ToolInputSummary, e Entry) {
	k := aggKey{Tool: e.ToolName, Input: e.ToolInput}
	s, ok := m[k]
	if !ok {
		s = &ToolInputSummary{ToolName: e.ToolName, ToolInput: e.ToolInput}
		m[k] = s
	}
	s.Count++
	if e.Forced {
		switch e.Decision {
		case "allow":
			s.ForcedAllow++
		case "deny":
			s.ForcedDeny++
		}
	}
}

// rankToolInputSummaries sorts with a deterministic tie-breaker so the
// output is stable across runs and CI, independent of map iteration order.
func rankToolInputSummaries(m map[aggKey]*ToolInputSummary, top int) []ToolInputSummary {
	if top <= 0 {
		return []ToolInputSummary{}
	}
	out := make([]ToolInputSummary, 0, len(m))
	for _, s := range m {
		out = append(out, *s)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		if out[i].ToolName != out[j].ToolName {
			return out[i].ToolName < out[j].ToolName
		}
		if out[i].ToolInput.Command != out[j].ToolInput.Command {
			return out[i].ToolInput.Command < out[j].ToolInput.Command
		}
		if out[i].ToolInput.FilePath != out[j].ToolInput.FilePath {
			return out[i].ToolInput.FilePath < out[j].ToolInput.FilePath
		}
		if out[i].ToolInput.Path != out[j].ToolInput.Path {
			return out[i].ToolInput.Path < out[j].ToolInput.Path
		}
		return out[i].ToolInput.Pattern < out[j].ToolInput.Pattern
	})
	if len(out) > top {
		out = out[:top]
	}
	return out
}

// humanInt formats an integer with thousands separators.
// Works correctly for math.MinInt64 by operating on the string representation
// rather than negating the numeric value.
func humanInt(n int64) string {
	s := strconv.FormatInt(n, 10)
	negative := strings.HasPrefix(s, "-")
	if negative {
		s = s[1:]
	}
	if len(s) <= 3 {
		if negative {
			return "-" + s
		}
		return s
	}
	// Insert commas from the right in groups of 3.
	var b strings.Builder
	firstGroup := len(s) % 3
	if firstGroup == 0 {
		firstGroup = 3
	}
	b.WriteString(s[:firstGroup])
	for i := firstGroup; i < len(s); i += 3 {
		b.WriteByte(',')
		b.WriteString(s[i : i+3])
	}
	if negative {
		return "-" + b.String()
	}
	return b.String()
}

// formatToolInputLine renders a ToolInputFields value as a single line of
// text for the details section. It is display-only: it collapses newlines
// and tabs to spaces so the table never breaks a row, and never mutates
// the stored value (which stays verbatim for JSON output).
func formatToolInputLine(tif ToolInputFields) string {
	var s string
	switch {
	case tif.Command != "":
		s = tif.Command
	case tif.FilePath != "":
		s = tif.FilePath
	case tif.Path != "" && tif.Pattern != "":
		s = tif.Pattern + " @ " + tif.Path
	case tif.Path != "":
		s = tif.Path
	case tif.Pattern != "":
		s = tif.Pattern
	default:
		return noInputPlaceholder
	}
	// Collapse line-breaking whitespace for table rendering only.
	s = strings.NewReplacer("\n", " ", "\r", " ", "\t", " ").Replace(s)
	return truncateRunes(s, maxDisplayToolInput)
}

// columnWidths tracks the formatted (humanInt) width of each numeric column
// so the table can be aligned without any column running over its header.
type columnWidths struct {
	date, total, allow, deny, fall, forcedAllow, forcedDeny, err, avg, inTok, outTok int
}

func computeColumnWidths(daily []DailySummary) columnWidths {
	cw := columnWidths{
		date:        len("Date"),
		total:       len("Total"),
		allow:       len("Allow"),
		deny:        len("Deny"),
		fall:        len("Fall"),
		forcedAllow: len("F.Allow"),
		forcedDeny:  len("F.Deny"),
		err:         len("Err"),
		avg:         len("Avg(ms)"),
		inTok:       len("Tokens(in"),
		outTok:      len("out)"),
	}
	for _, ds := range daily {
		cw.date = maxInt(cw.date, len(ds.Date))
		cw.total = maxInt(cw.total, len(humanInt(int64(ds.Total))))
		cw.allow = maxInt(cw.allow, len(humanInt(int64(ds.Allow))))
		cw.deny = maxInt(cw.deny, len(humanInt(int64(ds.Deny))))
		cw.fall = maxInt(cw.fall, len(humanInt(int64(ds.Fallthrough))))
		cw.forcedAllow = maxInt(cw.forcedAllow, len(humanInt(int64(ds.ForcedAllow))))
		cw.forcedDeny = maxInt(cw.forcedDeny, len(humanInt(int64(ds.ForcedDeny))))
		cw.err = maxInt(cw.err, len(humanInt(int64(ds.Errors))))
		cw.avg = maxInt(cw.avg, len(humanInt(int64(math.Round(ds.AvgElapsedMS)))))
		cw.inTok = maxInt(cw.inTok, len(humanInt(ds.TotalInputTokens)))
		cw.outTok = maxInt(cw.outTok, len(humanInt(ds.TotalOutputTokens)))
	}
	return cw
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func printTable(w io.Writer, report FullReport) {
	fmt.Fprintf(w, "ccgate metrics (%s)\n", report.Period)
	if report.DataRange != "" {
		fmt.Fprintf(w, "Data range: %s\n", report.DataRange)
	}
	fmt.Fprintln(w)

	if len(report.Daily) == 0 {
		fmt.Fprintln(w, "No data.")
		return
	}

	if report.PossiblyIncomplete {
		fmt.Fprintln(w, "Note: older entries of this period may have been rotated out")
		fmt.Fprintln(w)
	}

	printOutcomes(w, report.Outcomes)

	cw := computeColumnWidths(report.Daily)

	const autoColWidth = 6 // e.g. " 88.4%"
	fmt.Fprintf(w, "%-*s %*s %*s %*s %*s %*s %*s %*s %*s %*s %*s / %*s\n",
		cw.date, "Date",
		cw.total, "Total",
		cw.allow, "Allow",
		cw.deny, "Deny",
		cw.fall, "Fall",
		cw.forcedAllow, "F.Allow",
		cw.forcedDeny, "F.Deny",
		cw.err, "Err",
		autoColWidth, "Auto%",
		cw.avg, "Avg(ms)",
		cw.inTok, "Tokens(in",
		cw.outTok, "out)")
	for _, ds := range report.Daily {
		fmt.Fprintf(w, "%-*s %*s %*s %*s %*s %*s %*s %*s %*s %*s %*s / %*s\n",
			cw.date, ds.Date,
			cw.total, humanInt(int64(ds.Total)),
			cw.allow, humanInt(int64(ds.Allow)),
			cw.deny, humanInt(int64(ds.Deny)),
			cw.fall, humanInt(int64(ds.Fallthrough)),
			cw.forcedAllow, humanInt(int64(ds.ForcedAllow)),
			cw.forcedDeny, humanInt(int64(ds.ForcedDeny)),
			cw.err, humanInt(int64(ds.Errors)),
			autoColWidth, fmt.Sprintf("%.1f%%", ds.AutomationRate*100),
			cw.avg, humanInt(int64(math.Round(ds.AvgElapsedMS))),
			cw.inTok, humanInt(ds.TotalInputTokens),
			cw.outTok, humanInt(ds.TotalOutputTokens))
	}

	fmt.Fprintf(w, "\nAutomation rate: %.1f%% ((allow+deny) / total%s)\n", report.AutomationRate*100, forcedNote(report.Outcomes.Unsure))

	if len(report.Tools) > 0 {
		fmt.Fprintln(w)
		var parts []string
		for _, ts := range report.Tools {
			parts = append(parts, fmt.Sprintf("%s:%s", ts.ToolName, humanInt(int64(ts.Total))))
		}
		fmt.Fprintf(w, "Top tools: %s\n", strings.Join(parts, " "))
	}

	printTopSection(w, "Top fallthrough commands", report.FallthroughTop)
	printTopSection(w, "Top deny commands", report.DenyTop)
	printCredentialFailures(w, report.CredentialFailures)
}

// forcedNote tells readers of the automation rate how many of its
// decisions the LLM did not make.
func forcedNote(u UnsureOutcomes) string {
	forced := u.AutoAllowed + u.AutoDenied
	if forced == 0 {
		return ""
	}
	return fmt.Sprintf(", including %s decided by fallthrough_strategy", humanInt(int64(forced)))
}

// printOutcomes renders Outcomes as rows that add up to the total, with
// the breakdown of the unsure ones indented below.
func printOutcomes(w io.Writer, o Outcomes) {
	type row struct {
		label string
		count int
		note  string
	}
	rows := []row{
		{label: "LLM allowed", count: o.LLMAllow},
		{label: "LLM denied", count: o.LLMDeny},
		{label: "LLM was unsure", count: o.Unsure.Total},
	}
	if o.Unsure.Total > 0 {
		rows = append(rows,
			row{label: "  auto-allowed", count: o.Unsure.AutoAllowed, note: "fallthrough_strategy=allow"},
			row{label: "  auto-denied", count: o.Unsure.AutoDenied, note: "fallthrough_strategy=deny"},
			row{label: "  passed upstream", count: o.Unsure.PassedUpstream, note: "prompt of the AI tool"},
		)
	}
	rows = append(rows,
		row{label: "Not judged", count: o.NotJudged, note: formatKinds(o.NotJudgedByKind)},
		row{label: "Errors", count: o.Errors},
	)

	labelWidth, countWidth := 0, 0
	for _, r := range rows {
		labelWidth = maxInt(labelWidth, len(r.label))
		countWidth = maxInt(countWidth, len(humanInt(int64(r.count))))
	}
	fmt.Fprintf(w, "Outcomes of %s requests:\n", humanInt(int64(o.Total)))
	for _, r := range rows {
		line := fmt.Sprintf("  %-*s  %*s  %5.1f%%", labelWidth, r.label, countWidth, humanInt(int64(r.count)), percent(r.count, o.Total))
		if r.note != "" {
			line += "  " + r.note
		}
		fmt.Fprintln(w, line)
	}
	fmt.Fprintln(w)
}

func percent(n, total int) float64 {
	if total == 0 {
		return 0
	}
	return float64(n) / float64(total) * 100
}

func formatKinds(kinds map[string]int) string {
	parts := make([]string, 0, len(kinds))
	for _, kind := range slices.Sorted(maps.Keys(kinds)) {
		parts = append(parts, fmt.Sprintf("%s %s", kind, humanInt(int64(kinds[kind]))))
	}
	return strings.Join(parts, ", ")
}

// printCredentialFailures renders the new section. It deliberately
// mirrors printTopSection's layout (count then label) so users who
// already learned the report don't need to learn a second one.
func printCredentialFailures(w io.Writer, summaries []CredentialFailureSummary) {
	if len(summaries) == 0 {
		return
	}
	fmt.Fprintf(w, "\nCredential failures (%d):\n", len(summaries))
	srcWidth, reasonWidth, countWidth := len("source"), len("reason"), 0
	for _, s := range summaries {
		srcWidth = maxInt(srcWidth, len(s.Source))
		reasonWidth = maxInt(reasonWidth, len(s.Reason))
		countWidth = maxInt(countWidth, len(humanInt(int64(s.Count))))
	}
	for _, s := range summaries {
		fmt.Fprintf(w, "  %-*s  %-*s  %*s\n",
			srcWidth, s.Source,
			reasonWidth, s.Reason,
			countWidth, humanInt(int64(s.Count)))
	}
}

func printTopSection(w io.Writer, title string, summaries []ToolInputSummary) {
	if len(summaries) == 0 {
		return
	}
	fmt.Fprintf(w, "\n%s (top %d):\n", title, len(summaries))
	toolWidth := 0
	countWidth := 0
	formatted := make([]string, len(summaries))
	for i, s := range summaries {
		toolWidth = maxInt(toolWidth, len(s.ToolName))
		countWidth = maxInt(countWidth, len(humanInt(int64(s.Count))))
		formatted[i] = forcedLabel(s) + formatToolInputLine(s.ToolInput)
	}
	for i, s := range summaries {
		fmt.Fprintf(w, "  %-*s  %*s  %s\n",
			toolWidth, s.ToolName,
			countWidth, humanInt(int64(s.Count)),
			formatted[i])
	}
}

// forcedLabel marks a row whose requests fallthrough_strategy decided, in
// whole or in part.
func forcedLabel(s ToolInputSummary) string {
	var parts []string
	if s.ForcedAllow > 0 {
		parts = append(parts, fmt.Sprintf("%s auto-allowed", humanInt(int64(s.ForcedAllow))))
	}
	if s.ForcedDeny > 0 {
		parts = append(parts, fmt.Sprintf("%s auto-denied", humanInt(int64(s.ForcedDeny))))
	}
	if len(parts) == 0 {
		return ""
	}
	return "[" + strings.Join(parts, ", ") + "] "
}
