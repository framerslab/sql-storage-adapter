package storage

import "strings"

// SplitSQLStatements splits a multi-statement SQL script on top-level
// semicolons using the lexical rules of dialect, returning trimmed non-empty
// statements in input order.
//
// For DialectPostgres, splitting respects -- line comments, nested /* */ block
// comments, single-quoted strings ('' and E'...' backslash escapes),
// double-quoted identifiers (""), $$ / $tag$ dollar-quoted strings, and
// PostgreSQL 14+ BEGIN ATOMIC ... END SQL function bodies.
//
// For DialectSQLite, splitting respects -- line comments, non-nested /* */
// block comments, '...', "...", `...` quoted strings/identifiers (with doubled
// quote escapes), [...] bracketed identifiers, and CREATE TRIGGER ... BEGIN ...
// END compound bodies.
func SplitSQLStatements(script string, dialect Dialect) []string {
	if dialect == DialectSQLite {
		return splitSQLiteStatements(script)
	}
	return splitPostgresStatements(script)
}

func isWhitespaceByte(ch byte) bool {
	return ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' || ch == '\f' || ch == '\v'
}

func splitPostgresStatements(script string) []string {
	length := len(script)
	var statements []string
	var buf strings.Builder
	i := 0
	prevWord := ""
	compoundDepth := 0

	push := func() {
		trimmed := strings.TrimSpace(buf.String())
		if len(trimmed) > 0 {
			statements = append(statements, trimmed)
		}
		buf.Reset()
		prevWord = ""
		compoundDepth = 0
	}

	for i < length {
		ch := script[i]
		var next byte
		if i+1 < length {
			next = script[i+1]
		}

		// Line comment: -- ... \n
		if ch == '-' && next == '-' {
			buf.WriteByte(ch)
			buf.WriteByte(next)
			i += 2
			for i < length && script[i] != '\n' {
				buf.WriteByte(script[i])
				i++
			}
			continue
		}

		// Block comment: /* ... */ with PostgreSQL nesting
		if ch == '/' && next == '*' {
			buf.WriteByte(ch)
			buf.WriteByte(next)
			i += 2
			depth := 1
			for i < length && depth > 0 {
				c := script[i]
				var n byte
				if i+1 < length {
					n = script[i+1]
				}
				if c == '/' && n == '*' {
					buf.WriteByte(c)
					buf.WriteByte(n)
					i += 2
					depth++
				} else if c == '*' && n == '/' {
					buf.WriteByte(c)
					buf.WriteByte(n)
					i += 2
					depth--
				} else {
					buf.WriteByte(c)
					i++
				}
			}
			continue
		}

		// Single-quoted string: '...' with '' escape (and backslash escape for E'...')
		if ch == '\'' {
			escapes := i > 0 && (script[i-1] == 'E' || script[i-1] == 'e') &&
				(i < 2 || !isIdentPartByte(script[i-2]))
			prevWord = ""
			buf.WriteByte(ch)
			i++
			for i < length {
				c := script[i]
				if escapes && c == '\\' && i+1 < length {
					buf.WriteByte(c)
					buf.WriteByte(script[i+1])
					i += 2
					continue
				}
				if c == '\'' {
					if i+1 < length && script[i+1] == '\'' {
						buf.WriteString("''")
						i += 2
						continue
					}
					buf.WriteByte(c)
					i++
					break
				}
				buf.WriteByte(c)
				i++
			}
			continue
		}

		// Double-quoted identifier: "..." with "" escape
		if ch == '"' {
			prevWord = ""
			buf.WriteByte(ch)
			i++
			for i < length {
				c := script[i]
				if c == '"' {
					if i+1 < length && script[i+1] == '"' {
						buf.WriteString(`""`)
						i += 2
						continue
					}
					buf.WriteByte(c)
					i++
					break
				}
				buf.WriteByte(c)
				i++
			}
			continue
		}

		// Dollar-quoted string: $$...$$ or $tag$...$tag$
		if ch == '$' && (i == 0 || !isIdentPartByte(script[i-1])) {
			if tag := readDollarTag(script, i); tag != "" {
				prevWord = ""
				buf.WriteString(tag)
				i += len(tag)
				for i < length {
					if script[i] == '$' && strings.HasPrefix(script[i:], tag) {
						buf.WriteString(tag)
						i += len(tag)
						break
					}
					buf.WriteByte(script[i])
					i++
				}
				continue
			}
		}

		// Word tokens for BEGIN ATOMIC ... END tracking (skip single E/e before ')
		if isIdentStartByte(ch) {
			if (ch == 'E' || ch == 'e') && next == '\'' {
				prevWord = ""
				buf.WriteByte(ch)
				i++
				continue
			}
			end := i + 1
			for end < length && (isIdentStartByte(script[end]) || isDigitByte(script[end])) {
				end++
			}
			word := script[i:end]
			buf.WriteString(word)
			i = end

			upper := strings.ToUpper(word)
			if compoundDepth == 0 {
				if prevWord == "BEGIN" && upper == "ATOMIC" {
					compoundDepth = 1
				}
			} else {
				switch upper {
				case "CASE", "BEGIN":
					compoundDepth++
				case "END":
					compoundDepth--
				}
			}
			prevWord = upper
			continue
		}

		// Top-level statement separator
		if ch == ';' {
			if compoundDepth == 0 {
				push()
			} else {
				buf.WriteByte(ch)
				prevWord = ""
			}
			i++
			continue
		}

		if !isWhitespaceByte(ch) {
			prevWord = ""
		}
		buf.WriteByte(ch)
		i++
	}

	push()
	return statements
}

func splitSQLiteStatements(script string) []string {
	length := len(script)
	var statements []string
	from := 0
	wordCount := 0
	w0, w1 := "", ""
	inTrigger := false
	compoundDepth := 0

	push := func(to int) {
		trimmed := strings.TrimSpace(script[from:to])
		if len(trimmed) > 0 {
			statements = append(statements, trimmed)
		}
		from = to + 1
		wordCount = 0
		w0, w1 = "", ""
		inTrigger = false
		compoundDepth = 0
	}

	i := 0
	for i < length {
		ch := script[i]
		var next byte
		if i+1 < length {
			next = script[i+1]
		}
		switch {
		case ch == '-' && next == '-':
			if nl := strings.IndexByte(script[i+2:], '\n'); nl >= 0 {
				i = i + 2 + nl + 1
			} else {
				i = length
			}
		case ch == '/' && next == '*':
			if closeIdx := strings.Index(script[i+2:], "*/"); closeIdx >= 0 {
				i = i + 2 + closeIdx + 2
			} else {
				i = length
			}
		case ch == '\'' || ch == '"' || ch == '`':
			i++
			for i < length {
				if script[i] == ch {
					if i+1 < length && script[i+1] == ch {
						i += 2
						continue
					}
					break
				}
				i++
			}
			if i < length {
				i++
			}
		case ch == '[':
			if closeIdx := strings.IndexByte(script[i+1:], ']'); closeIdx >= 0 {
				i = i + 1 + closeIdx + 1
			} else {
				i = length
			}
		case isIdentStartByte(ch):
			end := i + 1
			for end < length && (isIdentStartByte(script[end]) || isDigitByte(script[end])) {
				end++
			}
			upper := strings.ToUpper(script[i:end])
			i = end

			switch wordCount {
			case 0:
				w0 = upper
			case 1:
				w1 = upper
				if w0 == "CREATE" && w1 == "TRIGGER" {
					inTrigger = true
				}
			case 2:
				if w0 == "CREATE" && (w1 == "TEMP" || w1 == "TEMPORARY") && upper == "TRIGGER" {
					inTrigger = true
				}
			}
			wordCount++

			if inTrigger {
				switch upper {
				case "BEGIN", "CASE":
					compoundDepth++
				case "END":
					if compoundDepth > 0 {
						compoundDepth--
					}
				}
			}
		case ch == ';':
			if compoundDepth == 0 {
				push(i)
			}
			i++
		default:
			i++
		}
	}
	if from <= length {
		trimmed := strings.TrimSpace(script[from:length])
		if len(trimmed) > 0 {
			statements = append(statements, trimmed)
		}
	}
	return statements
}
