package database

import (
	"fmt"
	"regexp"
	"strings"
)

// Plan describes the classification of a SQL statement.
type Plan struct {
	IsWrite     bool
	ReturnsRows bool
	Cacheable   bool
}

var (
	keywordRe      = regexp.MustCompile(`^([A-Za-z]+)`)
	returningRe    = regexp.MustCompile(`(?i)\bRETURNING\b`)
	writeKeywordRe = regexp.MustCompile(`(?i)\b(INSERT|UPDATE|DELETE|CREATE|DROP|ALTER)\b`)
)

// Classify determines the plan type of a SQL statement.
func Classify(sqlText string) (Plan, error) {
	s := strings.TrimSpace(sqlText)
	// Strip leading comments simply
	s = stripLineComments(s)
	s = strings.TrimSpace(s)
	m := keywordRe.FindStringSubmatch(s)
	if m == nil {
		return Plan{}, fmt.Errorf("pgsql: cannot classify: %.60q", s)
	}

	switch strings.ToUpper(m[1]) {
	case "SELECT", "EXPLAIN", "VALUES", "SHOW":
		return Plan{ReturnsRows: true, Cacheable: true}, nil
	case "INSERT", "UPDATE", "DELETE":
		return Plan{IsWrite: true, ReturnsRows: returningRe.MatchString(s)}, nil
	case "CREATE", "DROP", "ALTER":
		return Plan{IsWrite: true}, nil
	case "WITH":
		if writeKeywordRe.MatchString(s) {
			return Plan{
				IsWrite:     true,
				ReturnsRows: returningRe.MatchString(s),
				Cacheable:   false,
			}, nil
		}
		return Plan{ReturnsRows: true, Cacheable: true}, nil
	default:
		return Plan{}, fmt.Errorf("pgsql: unsupported statement %q", m[1])
	}
}

func stripLineComments(s string) string {
	var result strings.Builder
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
