package database

import (
	"fmt"
	"strings"
)

// Plan describes the classification of a SQL statement.
type Plan struct {
	IsWrite     bool
	ReturnsRows bool
	Cacheable   bool
}

// Classify determines the plan type of a SQL statement.
// The leading keyword is extracted without a regex, and write/RETURNING
// detection uses whole-word, case-insensitive substring checks.
func Classify(sqlText string) (Plan, error) {
	s := strings.TrimSpace(sqlText)
	// Strip leading comments simply.
	s = stripLineComments(s)
	s = strings.TrimSpace(s)
	if s == "" {
		return Plan{}, fmt.Errorf("pgsql: cannot classify: %.60q", sqlText)
	}
	// Extract the leading keyword without a regex.
	end := strings.IndexAny(s, " \t\n\r")
	keyword := s
	if end >= 0 {
		keyword = s[:end]
	}
	upper := strings.ToUpper(s)
	switch strings.ToUpper(keyword) {
	case "SELECT", "EXPLAIN", "VALUES", "SHOW":
		return Plan{ReturnsRows: true, Cacheable: true}, nil
	case "INSERT", "UPDATE", "DELETE":
		return Plan{IsWrite: true, ReturnsRows: hasWordUpper(upper, "RETURNING")}, nil
	case "CREATE", "DROP", "ALTER":
		return Plan{IsWrite: true}, nil
	case "WITH":
		if hasWriteKeywordUpper(upper) {
			return Plan{
				IsWrite:     true,
				ReturnsRows: hasWordUpper(upper, "RETURNING"),
				Cacheable:   false,
			}, nil
		}
		return Plan{ReturnsRows: true, Cacheable: true}, nil
	default:
		return Plan{}, fmt.Errorf("pgsql: unsupported statement %q", keyword)
	}
}

// hasWordUpper reports whether upper (s uppercased) contains word as a whole word.
func hasWordUpper(upper, word string) bool {
	upw := strings.ToUpper(word)
	for start := 0; start < len(upper); {
		i := strings.Index(upper[start:], upw)
		if i < 0 {
			return false
		}
		i += start
		// Character before the match must be non-alphanumeric or start of string.
		if i > 0 && isAlphanumeric(upper[i-1]) {
			start = i + len(upw)
			continue
		}
		// Character after the match must be non-alphanumeric or end of string.
		end := i + len(upw)
		if end < len(upper) && isAlphanumeric(upper[end]) {
			start = end
			continue
		}
		return true
	}
	return false
}

func isAlphanumeric(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
}

func hasWriteKeywordUpper(upper string) bool {
	for _, kw := range []string{"INSERT", "UPDATE", "DELETE", "CREATE", "DROP", "ALTER"} {
		if hasWordUpper(upper, kw) {
			return true
		}
	}
	return false
}

// stripLineComments removes ---style line comments from s.
// It avoids allocating when no comments are present.
func stripLineComments(s string) string {
	// Fast path: no comment markers at all.
	if !strings.Contains(s, "--") {
		return s
	}
	var result strings.Builder
	result.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if i+1 < len(s) && s[i] == '-' && s[i+1] == '-' {
			// Skip to end of line
			for i < len(s) && s[i] != '\n' {
				i++
			}
		} else {
			result.WriteByte(s[i])
		}
	}
	return result.String()
}
