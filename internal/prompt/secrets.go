package prompt

import "regexp"

// The conversation goes to the LLM provider, which may be another company
// than the one behind the AI tool, so values that look like credentials are
// masked first. This cannot find all of them.
const masked = "[REDACTED]"

// knownSecret matches credentials that are recognizable by themselves.
var knownSecret = regexp.MustCompile(
	`-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?(?:-----END [A-Z ]*PRIVATE KEY-----|$)` +
		`|\b(?:sk-[A-Za-z0-9_-]{16,}|gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|glpat-[A-Za-z0-9_-]{16,}|npm_[A-Za-z0-9]{20,}` +
		`|xox[a-z]-[A-Za-z0-9-]{10,}|A(?:KIA|SIA)[A-Z0-9]{16}|AIza[A-Za-z0-9_-]{30,}|eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}(?:\.[A-Za-z0-9_-]*)?)`)

// authorization and namedSecret match a value by what stands before it. The
// value has to be a literal: a variable such as $TOKEN gives nothing away.
var (
	authorization = regexp.MustCompile(`(?i)\b((?:bearer|basic)\s+)[A-Za-z0-9+/_.=~-]{8,}`)
	namedSecret   = regexp.MustCompile(`(?i)([a-z0-9_-]*(?:passw(?:or)?d|secret|token|api[_-]?key|access[_-]?key)[a-z0-9_-]*["']?(?:\s*[=:]\s*|\s+)["']?)[A-Za-z0-9+/_.=~][A-Za-z0-9+/_.=~-]{7,}`)
	urlPassword   = regexp.MustCompile(`(://[^\s/:@]+:)[^\s/@$]+(@)`)
)

// maskText masks what the user said. It leaves out the patterns that could
// also match ordinary sentences.
func maskText(s string) string {
	return urlPassword.ReplaceAllString(knownSecret.ReplaceAllString(s, masked), "${1}"+masked+"${2}")
}

// maskCall masks a tool call.
func maskCall(s string) string {
	s = authorization.ReplaceAllString(maskText(s), "${1}"+masked)
	return namedSecret.ReplaceAllString(s, "${1}"+masked)
}
