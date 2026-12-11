package storage

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

type scanRules struct {
	nestedComments bool
	dollarQuotes   bool
	escapeStrings  bool
	backticks      bool
	brackets       bool
}

type sqlSegment struct {
	code bool
	text string
}

var (
	postgresScanRules = scanRules{nestedComments: true, dollarQuotes: true, escapeStrings: true, backticks: false, brackets: false}
	sqliteScanRules   = scanRules{nestedComments: false, dollarQuotes: false, escapeStrings: false, backticks: true, brackets: true}
)

func isIdentStartByte(ch byte) bool {
	return (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || ch == '_' || ch >= 0x80
}

func isIdentPartByte(ch byte) bool {
	return isIdentStartByte(ch) || (ch >= '0' && ch <= '9') || ch == '$'
}

func isDigitByte(ch byte) bool {
	return ch >= '0' && ch <= '9'
}

// readDollarTag returns the dollar-quote delimiter ("$$" or "$tag$") starting
// at start, or "" if no valid delimiter starts there.
func readDollarTag(sqlText string, start int) string {
	n := len(sqlText)
	if start >= n || sqlText[start] != '$' || start+1 >= n {
		return ""
	}
	if sqlText[start+1] == '$' {
		return "$$"
	}
	if !isIdentStartByte(sqlText[start+1]) {
		return ""
	}
	end := start + 2
	for end < n && (isIdentStartByte(sqlText[end]) || isDigitByte(sqlText[end])) {
		end++
	}
	if end < n && sqlText[end] == '$' {
		return sqlText[start : end+1]
	}
	return ""
}

// scanSQL splits sqlText into alternating code segments and non-code segments
// (string literals, quoted identifiers, dollar-quoted strings, and comments)
// using the dialect's lexical rules.
func scanSQL(sqlText string, rules scanRules) []sqlSegment {
	var segments []sqlSegment
	length := len(sqlText)
	codeStart := 0
	i := 0

	keep := func(start, end int) {
		if start > codeStart {
			segments = append(segments, sqlSegment{code: true, text: sqlText[codeStart:start]})
		}
		segments = append(segments, sqlSegment{code: false, text: sqlText[start:end]})
		codeStart = end
	}

	for i < length {
		ch := sqlText[i]
		var next byte
		if i+1 < length {
			next = sqlText[i+1]
		}

		if ch == '-' && next == '-' {
			end := length
			if nl := strings.IndexByte(sqlText[i+2:], '\n'); nl >= 0 {
				end = i + 2 + nl
			}
			keep(i, end)
			i = end
			continue
		}

		if ch == '/' && next == '*' {
			end := i + 2
			depth := 1
			for end < length && depth > 0 {
				if rules.nestedComments && end+1 < length && sqlText[end] == '/' && sqlText[end+1] == '*' {
					depth++
					end += 2
				} else if end+1 < length && sqlText[end] == '*' && sqlText[end+1] == '/' {
					depth--
					end += 2
				} else {
					end++
				}
			}
			if end > length {
				end = length
			}
			keep(i, end)
			i = end
			continue
		}

		if ch == '\'' {
			escapes := rules.escapeStrings &&
				i > 0 && (sqlText[i-1] == 'E' || sqlText[i-1] == 'e') &&
				(i < 2 || !isIdentPartByte(sqlText[i-2]))
			end := i + 1
			for end < length {
				if escapes && sqlText[end] == '\\' {
					end += 2
					continue
				}
				if sqlText[end] == '\'' {
					if end+1 < length && sqlText[end+1] == '\'' {
						end += 2
						continue
					}
					end++
					break
				}
				end++
			}
			if end > length {
				end = length
			}
			keep(i, end)
			i = end
			continue
		}

		if ch == '"' || (rules.backticks && ch == '`') {
			end := i + 1
			for end < length {
				if sqlText[end] == ch {
					if end+1 < length && sqlText[end+1] == ch {
						end += 2
						continue
					}
					end++
					break
				}
				end++
			}
			if end > length {
				end = length
			}
			keep(i, end)
			i = end
			continue
		}

		if rules.brackets && ch == '[' {
			end := length
			if closeIdx := strings.IndexByte(sqlText[i+1:], ']'); closeIdx >= 0 {
				end = i + 1 + closeIdx + 1
			}
			keep(i, end)
			i = end
			continue
		}

		if rules.dollarQuotes && ch == '$' && (i == 0 || !isIdentPartByte(sqlText[i-1])) {
			if tag := readDollarTag(sqlText, i); tag != "" {
				end := length
				if closeIdx := strings.Index(sqlText[i+len(tag):], tag); closeIdx >= 0 {
					end = i + len(tag) + closeIdx + len(tag)
				}
				keep(i, end)
				i = end
				continue
			}
		}

		i++
	}

	if codeStart < length {
		segments = append(segments, sqlSegment{code: true, text: sqlText[codeStart:]})
	}
	return segments
}

// hasDollarPlaceholder reports whether code contains a $n positional
// placeholder outside an identifier (e.g. $1 matches; price$1 does not).
func hasDollarPlaceholder(code string) bool {
	n := len(code)
	for i := 0; i < n; i++ {
		if code[i] != '$' {
			continue
		}
		if i > 0 && isIdentPartByte(code[i-1]) {
			continue
		}
		if i+1 < n && isDigitByte(code[i+1]) {
			return true
		}
	}
	return false
}

// ToPostgresSQL translates ? positional placeholders to PostgreSQL $1, $2, ...
// placeholders outside string literals, E'...' escape strings, quoted
// identifiers, dollar-quoted strings, and (nested) comments.
//
// Rules matching @framers/sql-storage-adapter:
//   - A query that already uses $n placeholders in code is returned unchanged,
//     preserving PostgreSQL JSONB ? operators as written.
//   - Outside literals and comments, ?? becomes ? (the JSONB key-exists
//     operator), ?| and ?& stay operators (?|| and ?&& remain a placeholder
//     followed by || or &&).
//   - Each remaining ? becomes $1, $2, ... when argCount > 0; when argCount == 0
//     bare ? is preserved so parameterless JSONB ? queries work as written.
func ToPostgresSQL(query string, argCount int) string {
	if !strings.ContainsRune(query, '?') {
		return query
	}
	segments := scanSQL(query, postgresScanRules)
	for _, seg := range segments {
		if seg.code && hasDollarPlaceholder(seg.text) {
			return query
		}
	}

	var out strings.Builder
	out.Grow(len(query) + 16)
	index := 0
	for _, seg := range segments {
		if !seg.code {
			out.WriteString(seg.text)
			continue
		}
		code := seg.text
		for i := 0; i < len(code); i++ {
			ch := code[i]
			if ch != '?' {
				out.WriteByte(ch)
				continue
			}
			var after byte
			if i+1 < len(code) {
				after = code[i+1]
			}
			var after2 byte
			if i+2 < len(code) {
				after2 = code[i+2]
			}
			switch {
			case after == '?':
				out.WriteByte('?')
				i++
			case (after == '|' && after2 != '|') || (after == '&' && after2 != '&'):
				out.WriteByte('?')
				out.WriteByte(after)
				i++
			case argCount > 0:
				index++
				out.WriteByte('$')
				out.WriteString(strconv.Itoa(index))
			default:
				out.WriteByte('?')
			}
		}
	}
	return out.String()
}

// ToSQLiteSQL translates PostgreSQL-style $1, $2, ... positional placeholders
// to SQLite ? placeholders outside literals, quoted identifiers (including
// backticks), and comments, reordering and duplicating args to match each $n
// reference.
//
// Statements without $n placeholders pass through unchanged. Statements that
// mix ? and $n placeholders in SQL code are rejected with an error, as are
// out-of-range $n references ($0 or n > len(args)).
func ToSQLiteSQL(query string, args []any) (string, []any, error) {
	if !strings.ContainsRune(query, '$') {
		return query, args, nil
	}
	segments := scanSQL(query, sqliteScanRules)

	foundDollar := false
	foundQuestion := false
	for _, seg := range segments {
		if !seg.code {
			continue
		}
		if hasDollarPlaceholder(seg.text) {
			foundDollar = true
		}
		if strings.ContainsRune(seg.text, '?') {
			foundQuestion = true
		}
	}
	if !foundDollar {
		return query, args, nil
	}
	if foundQuestion {
		return "", nil, errors.New("statement mixes ? and $n placeholders; use either ? or $1, $2, ...")
	}

	var out strings.Builder
	out.Grow(len(query))
	reordered := make([]any, 0, len(args))

	for _, seg := range segments {
		if !seg.code {
			out.WriteString(seg.text)
			continue
		}
		code := seg.text
		for i := 0; i < len(code); i++ {
			if code[i] == '$' && (i == 0 || !isIdentPartByte(code[i-1])) && i+1 < len(code) && isDigitByte(code[i+1]) {
				end := i + 2
				for end < len(code) && isDigitByte(code[end]) {
					end++
				}
				n, err := strconv.Atoi(code[i+1 : end])
				if err != nil || n < 1 || n > len(args) {
					return "", nil, fmt.Errorf("placeholder $%s out of range for %d argument(s)", code[i+1:end], len(args))
				}
				out.WriteByte('?')
				reordered = append(reordered, args[n-1])
				i = end - 1
				continue
			}
			out.WriteByte(code[i])
		}
	}
	return out.String(), reordered, nil
}
