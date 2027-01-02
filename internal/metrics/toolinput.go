package metrics

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"fmt"
	"unicode/utf8"
)

// HashToolInput identifies a tool input whatever its spacing and the order
// of its fields.
func HashToolInput(raw []byte) (string, error) {
	const hashLen = 16
	value := jsontext.Value(append([]byte(nil), raw...))
	if err := value.Canonicalize(); err != nil {
		return "", fmt.Errorf("canonicalize the tool input: %w", err)
	}
	sum := sha256.Sum256(value)
	return hex.EncodeToString(sum[:])[:hashLen], nil
}

const maxToolInputFieldLen = 2000

// CapToolInput applies a length cap (rune-wise truncate) to each field of
// ToolInputFields destined for JSONL persistence. It does NOT normalize
// whitespace: the original command text is preserved verbatim so the entry
// can be read back without being mangled.
func CapToolInput(tif ToolInputFields) ToolInputFields {
	tif.Command = truncateRunes(tif.Command, maxToolInputFieldLen)
	tif.FilePath = truncateRunes(tif.FilePath, maxToolInputFieldLen)
	tif.Path = truncateRunes(tif.Path, maxToolInputFieldLen)
	tif.Pattern = truncateRunes(tif.Pattern, maxToolInputFieldLen)
	return tif
}

// IsCut reports whether CapToolInput may have shortened a field.
func IsCut(tif ToolInputFields) bool {
	for _, s := range []string{tif.Command, tif.FilePath, tif.Path, tif.Pattern} {
		if utf8.RuneCountInString(s) >= maxToolInputFieldLen {
			return true
		}
	}
	return false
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
