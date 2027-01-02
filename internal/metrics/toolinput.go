package metrics

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"unicode/utf8"
)

const (
	maxToolInputFieldLen = 2000

	// maxArgumentLen caps each string inside ToolInputFields.Arguments, so
	// that a long body does not push the other arguments out of the record.
	maxArgumentLen = 200

	mcpToolPrefix    = "mcp__"
	redactedArgument = "[REDACTED]"
)

// secretArgumentWords mark argument names whose string values are never
// recorded.
var secretArgumentWords = []string{"password", "passwd", "secret", "token", "apikey", "authorization", "credential", "privatekey"}

// NewToolInput builds the recorded form of one tool_input. raw is the
// tool_input as the AI tool sent it.
func NewToolInput(toolName string, fields ToolInputFields, raw json.RawMessage) ToolInputFields {
	if fields == (ToolInputFields{}) || strings.HasPrefix(toolName, mcpToolPrefix) {
		fields.Arguments = CompactArguments(raw)
	}
	return CapToolInput(fields)
}

// CompactArguments renders raw as one line of JSON with long strings
// shortened and secrets removed. It returns "" when there are no arguments.
func CompactArguments(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		slog.Warn("metrics: cannot parse tool_input, leaving it out of the record", "error", err)
		return ""
	}
	if m, ok := v.(map[string]any); v == nil || ok && len(m) == 0 {
		return ""
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(compactValue(v)); err != nil {
		slog.Warn("metrics: cannot encode tool_input, leaving it out of the record", "error", err)
		return ""
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func compactValue(v any) any {
	switch v := v.(type) {
	case string:
		if n := utf8.RuneCountInString(v); n > maxArgumentLen {
			return fmt.Sprintf("%s... (%d more characters)", truncateRunes(v, maxArgumentLen), n-maxArgumentLen)
		}
		return v
	case []any:
		for i := range v {
			v[i] = compactValue(v[i])
		}
		return v
	case map[string]any:
		for name, value := range v {
			if _, isString := value.(string); isString && isSecretArgument(name) {
				v[name] = redactedArgument
				continue
			}
			v[name] = compactValue(value)
		}
		return v
	default:
		return v
	}
}

func isSecretArgument(name string) bool {
	name = strings.NewReplacer("_", "", "-", "").Replace(strings.ToLower(name))
	for _, word := range secretArgumentWords {
		if strings.Contains(name, word) {
			return true
		}
	}
	return false
}

// CapToolInput applies a length cap (rune-wise truncate) to each field of
// ToolInputFields destined for JSONL persistence. It does NOT normalize
// whitespace: the original command text is preserved verbatim so the entry
// can be read back without being mangled.
func CapToolInput(tif ToolInputFields) ToolInputFields {
	tif.Command = truncateRunes(tif.Command, maxToolInputFieldLen)
	tif.FilePath = truncateRunes(tif.FilePath, maxToolInputFieldLen)
	tif.Path = truncateRunes(tif.Path, maxToolInputFieldLen)
	tif.Pattern = truncateRunes(tif.Pattern, maxToolInputFieldLen)
	tif.Arguments = truncateRunes(tif.Arguments, maxToolInputFieldLen)
	return tif
}

func truncateRunes(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	runes := []rune(s)
	if len(runes) > maxLen {
		return string(runes[:maxLen])
	}
	return s
}
