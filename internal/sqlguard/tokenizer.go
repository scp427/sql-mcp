package sqlguard

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Dialect selects the lexer rules that affect injection-resistant analysis.
type Dialect string

const (
	MySQL    Dialect = "mysql"
	Postgres Dialect = "postgresql"
	SQLite   Dialect = "sqlite"
)

type tokKind uint8

const (
	tokWord tokKind = iota
	tokQuotedIdent
	tokString
	tokNumber
	tokPunct
)

type token struct {
	kind tokKind
	text string
	pos  int
}

func (t token) isWord(w string) bool {
	return t.kind == tokWord && strings.EqualFold(t.text, w)
}

func (t token) isPunct(p string) bool {
	return t.kind == tokPunct && t.text == p
}

func (t token) ident() (string, bool) {
	switch t.kind {
	case tokWord, tokQuotedIdent:
		return t.text, true
	default:
		return "", false
	}
}

func isIdentStart(r rune) bool {
	return r == '_' || unicode.IsLetter(r)
}

func isIdentPart(r rune) bool {
	return r == '_' || r == '$' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

func isASCIICommentSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v'
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isASCIILetter(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// scanDollarQuoted recognizes PostgreSQL $tag$...$tag$ strings. It reports
// ok=false when the input only looks like a positional parameter ($1).
func scanDollarQuoted(src string, start int) (end int, ok bool, err error) {
	n := len(src)
	j := start + 1
	if j < n && src[j] == '$' {
		idx := strings.Index(src[j+1:], "$$")
		if idx < 0 {
			return 0, true, fmt.Errorf("unterminated dollar-quoted string")
		}
		return j + 1 + idx + 2, true, nil
	}
	if j < n && (isASCIILetter(src[j]) || src[j] == '_') {
		k := j
		for k < n && (isASCIILetter(src[k]) || isDigit(src[k]) || src[k] == '_') {
			k++
		}
		if k < n && src[k] == '$' {
			delim := src[start : k+1]
			idx := strings.Index(src[k+1:], delim)
			if idx < 0 {
				return 0, true, fmt.Errorf("unterminated dollar-quoted string")
			}
			return k + 1 + idx + len(delim), true, nil
		}
	}
	return 0, false, nil
}

func tokenize(d Dialect, src string) ([]token, error) {
	src = strings.TrimPrefix(src, "\uFEFF")
	var out []token
	i, n := 0, len(src)
	for i < n {
		r, size := utf8.DecodeRuneInString(src[i:])
		if unicode.IsSpace(r) {
			i += size
			continue
		}
		c := src[i]

		if c == '-' && i+1 < n && src[i+1] == '-' {
			// MySQL only treats "--" as a comment when followed by whitespace or EOF.
			isComment := true
			if d == MySQL && i+2 < n && !isASCIICommentSpace(src[i+2]) {
				isComment = false
			}
			if isComment {
				i += 2
				for i < n && src[i] != '\n' {
					i++
				}
				continue
			}
		}
		if d == MySQL && c == '#' {
			for i < n && src[i] != '\n' {
				i++
			}
			continue
		}
		if c == '/' && i+1 < n && src[i+1] == '*' {
			if d == MySQL && i+2 < n {
				if src[i+2] == '!' || (src[i+2] == 'M' && i+3 < n && src[i+3] == '!') {
					return nil, fmt.Errorf("executable comments are not supported")
				}
			}
			j := i + 2
			depth := 1
			for j < n && depth > 0 {
				if d == Postgres && j+1 < n && src[j] == '/' && src[j+1] == '*' {
					depth++
					j += 2
					continue
				}
				if j+1 < n && src[j] == '*' && src[j+1] == '/' {
					depth--
					j += 2
					continue
				}
				j++
			}
			if depth != 0 {
				return nil, fmt.Errorf("unterminated block comment")
			}
			i = j
			continue
		}

		// PostgreSQL escape string: E'...' (also e'...').
		if d == Postgres && (c == 'e' || c == 'E') && i+1 < n && src[i+1] == '\'' {
			_, next, err := scanQuoted(src, i+1, '\'', true)
			if err != nil {
				return nil, err
			}
			out = append(out, token{kind: tokString, pos: i})
			i = next
			continue
		}

		switch c {
		case '\'':
			content, next, err := scanQuoted(src, i, '\'', d == MySQL)
			if err != nil {
				return nil, err
			}
			out = append(out, token{kind: tokString, text: content, pos: i})
			i = next
			continue
		case '"':
			if d == MySQL {
				content, next, err := scanQuoted(src, i, '"', true)
				if err != nil {
					return nil, err
				}
				out = append(out, token{kind: tokString, text: content, pos: i})
				i = next
				continue
			}
			content, next, err := scanQuoted(src, i, '"', false)
			if err != nil {
				return nil, err
			}
			out = append(out, token{kind: tokQuotedIdent, text: content, pos: i})
			i = next
			continue
		case '`':
			if d == MySQL || d == SQLite {
				content, next, err := scanQuoted(src, i, '`', false)
				if err != nil {
					return nil, err
				}
				out = append(out, token{kind: tokQuotedIdent, text: content, pos: i})
				i = next
				continue
			}
		case '[':
			if d == SQLite {
				content, next, err := scanBracketIdent(src, i)
				if err != nil {
					return nil, err
				}
				out = append(out, token{kind: tokQuotedIdent, text: content, pos: i})
				i = next
				continue
			}
		}

		if d == Postgres && c == '$' {
			next, ok, err := scanDollarQuoted(src, i)
			if err != nil {
				return nil, err
			}
			if ok {
				out = append(out, token{kind: tokString, pos: i})
				i = next
				continue
			}
		}

		if isDigit(c) {
			j := i + 1
			for j < n && (isDigit(src[j]) || src[j] == '.') {
				j++
			}
			out = append(out, token{kind: tokNumber, text: src[i:j], pos: i})
			i = j
			continue
		}
		if r < utf8.RuneSelf {
			if isIdentStart(r) || r == '$' {
				j := i + size
				for j < n {
					r2, size2 := utf8.DecodeRuneInString(src[j:])
					if !isIdentPart(r2) {
						break
					}
					j += size2
				}
				out = append(out, token{kind: tokWord, text: src[i:j], pos: i})
				i = j
				continue
			}
		} else if isIdentStart(r) {
			j := i + size
			for j < n {
				r2, size2 := utf8.DecodeRuneInString(src[j:])
				if !isIdentPart(r2) {
					break
				}
				j += size2
			}
			out = append(out, token{kind: tokWord, text: src[i:j], pos: i})
			i = j
			continue
		}

		out = append(out, token{kind: tokPunct, text: src[i : i+size], pos: i})
		i += size
	}
	return out, nil
}

// scanQuoted scans a quoted region starting at the opening quote. Doubling the
// quote character always escapes it; backslash escaping applies only when
// requested (MySQL strings and PostgreSQL E” strings).
func scanQuoted(src string, start int, quote byte, backslash bool) (string, int, error) {
	var b strings.Builder
	i := start + 1
	n := len(src)
	for i < n {
		c := src[i]
		if backslash && c == '\\' && i+1 < n {
			b.WriteByte(c)
			b.WriteByte(src[i+1])
			i += 2
			continue
		}
		if c == quote {
			if i+1 < n && src[i+1] == quote {
				b.WriteByte(quote)
				i += 2
				continue
			}
			return b.String(), i + 1, nil
		}
		b.WriteByte(c)
		i++
	}
	return "", 0, fmt.Errorf("unterminated quoted token")
}

func scanBracketIdent(src string, start int) (string, int, error) {
	n := len(src)
	for i := start + 1; i < n; i++ {
		if src[i] == ']' {
			return src[start+1 : i], i + 1, nil
		}
	}
	return "", 0, fmt.Errorf("unterminated bracketed identifier")
}
