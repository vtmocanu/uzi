package store

import (
	"fmt"
	"strings"
	"testing"
)

// lexSQL is the one left-to-right lexer the run_usage writer guard parses SQL with. It returns
// two strings, each the same length as s:
//
//   - norm: comments blanked (one space per byte, newlines kept), everything else verbatim, quoted
//     text included, so a quoted target such as public."run_usage" can still be read.
//   - mask: norm with the interior of every string and quoted identifier replaced by 'x' (the quote
//     delimiters stay), so structural parsing (statement splitting, parentheses, keywords) never
//     sees text inside a quote. A dollar-quoted body is lexed recursively and carries that body's
//     own mask, so comments inside a plpgsql body are stripped and its code stays visible; a
//     dollar-quoted literal is text (see below).
//
// Rules, outside any quote:
//   - "--" runs to the newline (\n or \r); "/* */" nests; an unterminated block comment is an error.
//   - '...' uses a doubled single quote for a quote and treats backslash literally; E'...' / e'...' (opening only when
//     the byte before the E is not an identifier byte) also lets a backslash escape the next byte.
//     A string continues across whitespace containing a newline, 'a'<newline>'b', in the same mode;
//     "--" comments count as that whitespace (a "/* */" comment does not, as in PostgreSQL).
//   - A vertical tab is whitespace in PostgreSQL 16+ but not in Go's regexp \s, so it is mapped to a
//     space outside quotes.
//   - "..." uses a doubled double quote for a quote.
//   - A dollar quote ($$ or $tag$, tag = letter/_/high-byte then word bytes) opens only when the
//     previous byte is not an identifier byte, so $1 stays a parameter and foo$bar$ an identifier.
//     The closing tag is found by plain text search. The span is then classified from the mask of
//     the current statement so far (sqlDollarIsBody), so comments between keywords are ignored:
//   - Body: the top-level AS clause of CREATE [OR REPLACE] FUNCTION|PROCEDURE, or the span after a
//     DO / DO LANGUAGE <name> that starts the statement (a LANGUAGE clause after the span is
//     allowed). A statement also starts directly after a depth-0 BEGIN ATOMIC (the SQL-standard
//     routine body, entered without dollar quotes), and inside a dollar body a plpgsql statement
//     also starts directly after BEGIN, THEN, ELSE or LOOP. A body is lexed on its own,
//     recursively, with its own statement start; its opening and closing tags are blanked to
//     spaces in both outputs.
//   - Literal: any other span, including one that opens inside the part a caller skipped
//     (lexSQLFrom). norm keeps its bytes, tags included; mask turns its contents into 'x' and its
//     tags into spaces ("$" is an identifier byte, so a kept tag would glue $$a$$DELETE into one
//     word). A literal makes no statement boundary, no comment and no error.
//   - An unterminated string, quoted identifier or dollar quote keeps the rest of the text (or of
//     that dollar body) verbatim, without an error.
//
// Entry points: lexSQL starts the first statement at byte 0; lexSQLFrom(s, start) starts it at
// start (sqlcStatements skips its annotation tail that way, so a DO or CREATE on the next line
// starts the statement); lexSQLAllBodies treats every dollar span as a body (the Go-literal scan,
// whose contract is that more text counts, never less).
//
// Not handled (recorded limits of the guard built on this lexer): dynamic SQL assembled and run
// through EXECUTE format(...), including a dollar literal executed inside a body (EXECUTE $q$...$q$,
// EXECUTE format($q$...$q$, x), or q := $q$...$q$; EXECUTE q), which is text; a DO or routine body
// reached through any other prefix shape, which is a literal; a depth-0 token spelled BEGIN, THEN,
// ELSE or LOOP inside a body always counts as a statement start (an over-scan, fail-safe); a quote
// or dollar opener in a sqlc annotation tail, which is lexed as SQL and can move the statement
// start or open a literal that hides the next line; a line starting "-- name:" inside a multiline
// dollar literal in a sqlc query file, which sqlcStatements splits there on the raw text; COPY run_usage FROM; U&"..." / U&'...' escapes; function bodies defined at or below
// migration 00549, which the migration scan skips; TRUNCATE ... CASCADE, which empties run_usage
// through its foreign key (migration 00062) without naming it; and a function or DO body given as
// a single-quoted string (AS 'DELETE FROM run_usage'), which is lexed as a string.
func lexSQL(s string) (norm, mask string, err error) { return lexSQLMode(s, 0, false) }

// lexSQLFrom is lexSQL with the first statement starting at byte start, not 0.
func lexSQLFrom(s string, start int) (norm, mask string, err error) {
	return lexSQLMode(s, start, false)
}

// lexSQLAllBodies is lexSQL with every dollar span lexed as a body.
func lexSQLAllBodies(s string) (norm, mask string, err error) { return lexSQLMode(s, 0, true) }

func lexSQLMode(s string, start int, allBodies bool) (norm, mask string, err error) {
	n, m := []byte(s), []byte(s)
	if err := lexSQLInto(s, n, m, start, false, allBodies); err != nil {
		return "", "", err
	}
	return string(n), string(m), nil
}

func isSQLIdentByte(b byte) bool {
	return b == '_' || b == '$' || b >= 0x80 || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

func isSQLTagStart(b byte) bool {
	return b == '_' || b >= 0x80 || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

// sqlDollarTag returns the dollar-quote tag s opens with ("$$" or "$tag$"), or "".
func sqlDollarTag(s string) string {
	if len(s) < 2 {
		return ""
	}
	if s[1] == '$' {
		return "$$"
	}
	if !isSQLTagStart(s[1]) {
		return ""
	}
	j := 2
	for j < len(s) && (isSQLTagStart(s[j]) || s[j] >= '0' && s[j] <= '9') {
		j++
	}
	if j < len(s) && s[j] == '$' {
		return s[:j+1]
	}
	return ""
}

// sqlQuotedEnd returns the index of the quote closing the one at src[i], or -1 when unterminated.
func sqlQuotedEnd(src string, i int, q byte, backslash bool) int {
	for j := i + 1; j < len(src); j++ {
		switch {
		case backslash && src[j] == '\\':
			j++
		case src[j] == q:
			if j+1 < len(src) && src[j+1] == q {
				j++
				continue
			}
			return j
		}
	}
	return -1
}

// sqlTok is one token of a statement prefix read from the mask: a word (upper-cased), a quoted
// token (its interior is x-filled in the mask) or a single punctuation byte, with its paren depth.
type sqlTok struct {
	text  string
	kind  byte // 'w' word, 'q' quoted, 'p' punctuation
	depth int
}

// sqlPrefixTokens splits a mask prefix into tokens. A '...' token followed by whitespace holding a
// newline and another '...' is one token (approximately the lexer's string continuation; it also
// merges across a blanked /* */ comment, which only over-scans invalid SQL), and an E or e glued to
// a following quote belongs to that quoted token.
func sqlPrefixTokens(p string) []sqlTok {
	var out []sqlTok
	depth := 0
	for i := 0; i < len(p); {
		c := p[i]
		switch {
		case strings.IndexByte(" \t\r\n\f\v", c) >= 0:
			i++
		case c == '\'' || c == '"':
			end := len(p)
			if j := strings.IndexByte(p[i+1:], c); j >= 0 {
				end = i + 1 + j + 1
			}
			for c == '\'' && end < len(p) {
				k, nl := end, false
				for k < len(p) && strings.IndexByte(" \t\r\n\f\v", p[k]) >= 0 {
					nl = nl || p[k] == '\n' || p[k] == '\r'
					k++
				}
				if !nl || k >= len(p) || p[k] != '\'' {
					break
				}
				end = len(p)
				if j := strings.IndexByte(p[k+1:], '\''); j >= 0 {
					end = k + 1 + j + 1
				}
			}
			out = append(out, sqlTok{text: p[i:end], kind: 'q', depth: depth})
			i = end
		case isSQLIdentByte(c):
			j := i
			for j < len(p) && isSQLIdentByte(p[j]) {
				j++
			}
			if j-i == 1 && (c == 'E' || c == 'e') && j < len(p) && p[j] == '\'' {
				i = j // the quote branch reads E'...' as one quoted token
				continue
			}
			out = append(out, sqlTok{text: strings.ToUpper(p[i:j]), kind: 'w', depth: depth})
			i = j
		default:
			if c == ')' || c == ']' {
				depth--
			}
			out = append(out, sqlTok{text: string(c), kind: 'p', depth: depth})
			if c == '(' || c == '[' {
				depth++
			}
			i++
		}
	}
	return out
}

// sqlDollarIsBody reports whether a dollar span whose statement prefix (from the mask) is prefix
// is a routine or DO body. A keyword leads when it is the first token of the prefix, directly
// follows a depth-0 BEGIN ATOMIC, or, inside a body (inBody), directly follows a depth-0 BEGIN, THEN, ELSE or LOOP, where a plpgsql statement
// starts. Body: the prefix ends with a leading DO or DO LANGUAGE <name>, or it ends with a depth-0
// AS and holds a leading CREATE [OR REPLACE] FUNCTION|PROCEDURE at depth 0.
func sqlDollarIsBody(prefix string, inBody bool) bool {
	toks := sqlPrefixTokens(prefix)
	n := len(toks)
	word := func(k int, w string) bool {
		return k >= 0 && k < n && toks[k].kind == 'w' && toks[k].depth == 0 && toks[k].text == w
	}
	lead := func(k int) bool {
		if k == 0 {
			return true
		}
		// BEGIN ATOMIC opens a SQL-standard routine body without dollar quotes, so its first
		// statement leads at the outer level too.
		if word(k-1, "ATOMIC") && word(k-2, "BEGIN") {
			return true
		}
		return inBody && (word(k-1, "BEGIN") || word(k-1, "THEN") || word(k-1, "ELSE") || word(k-1, "LOOP"))
	}
	if word(n-1, "DO") && lead(n-1) {
		return true
	}
	if n >= 3 && word(n-3, "DO") && word(n-2, "LANGUAGE") && (toks[n-1].kind == 'w' || toks[n-1].kind == 'q') && lead(n-3) {
		return true
	}
	if !word(n-1, "AS") {
		return false
	}
	for k := 0; k < n-1; k++ {
		if !word(k, "CREATE") || !lead(k) {
			continue
		}
		j := k + 1
		if word(j, "OR") && word(j+1, "REPLACE") {
			j += 2
		}
		if word(j, "FUNCTION") || word(j, "PROCEDURE") {
			return true
		}
	}
	return false
}

// lexSQLInto lexes src into n and m (both copies of src). stmtStart is where the current statement
// starts; inBody marks a recursive call for a dollar body; allBodies lexes every dollar span as a
// body.
func lexSQLInto(src string, n, m []byte, stmtStart int, inBody, allBodies bool) error {
	blank := func(a, b int) {
		for k := a; k < b; k++ {
			if src[k] != '\n' && src[k] != '\r' {
				n[k], m[k] = ' ', ' '
			}
		}
	}
	for i := 0; i < len(src); {
		c := src[i]
		switch {
		case c == '-' && i+1 < len(src) && src[i+1] == '-':
			end := strings.IndexAny(src[i:], "\r\n")
			if end < 0 {
				end = len(src)
			} else {
				end += i
			}
			blank(i, end)
			i = end
		case c == '/' && i+1 < len(src) && src[i+1] == '*':
			depth, j := 1, i+2
			for j < len(src) && depth > 0 {
				switch {
				case src[j] == '/' && j+1 < len(src) && src[j+1] == '*':
					depth++
					j += 2
				case src[j] == '*' && j+1 < len(src) && src[j+1] == '/':
					depth--
					j += 2
				default:
					j++
				}
			}
			if depth > 0 {
				return fmt.Errorf("unterminated /* comment starting at byte %d", i)
			}
			blank(i, j)
			i = j
		case c == '\'' || c == '"':
			esc := c == '\'' && i > 0 && (src[i-1] == 'E' || src[i-1] == 'e') && (i == 1 || !isSQLIdentByte(src[i-2]))
			end := sqlQuotedEnd(src, i, c, esc)
			if end < 0 {
				return nil
			}
			for k := i + 1; k < end; k++ {
				m[k] = 'x'
			}
			i = end + 1
			// A string continues across whitespace holding a newline, as 'a'<newline>'b', in the
			// same escape mode as the segment before it.
			for c == '\'' {
				j, nl := i, false
				for j < len(src) {
					if strings.IndexByte(" \t\r\n\f\v", src[j]) >= 0 {
						nl = nl || src[j] == '\n' || src[j] == '\r'
						j++
					} else if src[j] == '-' && j+1 < len(src) && src[j+1] == '-' {
						// A "--" comment is whitespace here; the newline that ends it is the
						// required newline.
						e := strings.IndexAny(src[j:], "\r\n")
						if e < 0 {
							e = len(src) - j
						}
						blank(j, j+e)
						j += e
					} else {
						break
					}
				}
				if !nl || j >= len(src) || src[j] != '\'' {
					break
				}
				next := sqlQuotedEnd(src, j, '\'', esc)
				if next < 0 {
					return nil
				}
				for k := j + 1; k < next; k++ {
					m[k] = 'x'
				}
				i = next + 1
			}
		case c == '$' && (i == 0 || !isSQLIdentByte(src[i-1])):
			tag := sqlDollarTag(src[i:])
			if tag == "" {
				i++
				continue
			}
			bodyStart := i + len(tag)
			k := strings.Index(src[bodyStart:], tag)
			if k < 0 {
				return nil
			}
			bodyEnd := bodyStart + k
			// A span that opens before the statement start (in a part the caller skipped) is a
			// literal; never slice the mask backwards.
			if allBodies || i >= stmtStart && sqlDollarIsBody(string(m[stmtStart:i]), inBody) {
				// A body has its own statement start, relative to the body slice.
				if err := lexSQLInto(src[bodyStart:bodyEnd], n[bodyStart:bodyEnd], m[bodyStart:bodyEnd], 0, true, allBodies); err != nil {
					return err
				}
				// The tags are delimiters, not text: blank them so a body that starts or ends at a
				// tag ($$DELETE FROM run_usage$$) is not glued to the tag bytes.
				blank(i, bodyStart)
				blank(bodyEnd, bodyEnd+len(tag))
			} else {
				// A literal is text: norm keeps every byte, the mask hides the contents as 'x' (as
				// for a single-quoted string) and the tags as spaces.
				for k := i; k < bodyEnd+len(tag); k++ {
					if k < bodyStart || k >= bodyEnd {
						m[k] = ' '
					} else {
						m[k] = 'x'
					}
				}
			}
			i = bodyEnd + len(tag)
		case c == '\v':
			// Vertical tab is whitespace in PostgreSQL 16+ but not in Go's regexp \s.
			n[i], m[i] = ' ', ' '
			i++
		default:
			if c == ';' && i+1 > stmtStart {
				stmtStart = i + 1
			}
			i++
		}
	}
	return nil
}

func TestLexSQL(t *testing.T) {
	type tc struct{ in, norm, mask string }
	sp := func(n int) string { return strings.Repeat(" ", n) }
	xs := func(n int) string { return strings.Repeat("x", n) }
	cases := map[string]tc{
		"line comment":      {"a -- b 'c\nd", "a        \nd", "a        \nd"},
		"block comment":     {"a /* b */ c", "a         c", "a         c"},
		"nested comment":    {"a /* b /* c */ d */ e", "a                   e", "a                   e"},
		"string":            {"a 'b/*' c", "a 'b/*' c", "a 'xxx' c"},
		"doubled quote":     {"'a''/*b'", "'a''/*b'", "'xxxxxx'"},
		"backslash literal": {`'a\' /* c */`, `'a\'        `, `'xx'        `},
		"escape string":     {`E'a\'/*' x`, `E'a\'/*' x`, `E'xxxxx' x`},
		"lower escape":      {`e'\\' /**/`, `e'\\'     `, `e'xx'     `},
		"E in identifier":   {`fooE'a\' /**/`, `fooE'a\'     `, `fooE'xx'     `},
		"quoted ident":      {`"a/*""b" c`, `"a/*""b" c`, `"xxxxxx" c`},
		"param":             {"$1 /* x */", "$1        ", "$1        "},
		"identifier dollar": {"foo$bar$ 'a'", "foo$bar$ 'a'", "foo$bar$ 'x'"},
		// A DO body is lexed as code.
		"dollar body":         {"DO $$ 'a' -- c\nz $$", "DO " + sp(3) + "'a'" + sp(5) + "\nz" + sp(3), "DO " + sp(3) + "'x'" + sp(5) + "\nz" + sp(3)},
		"tagged dollar":       {"DO $t$ a /* c */ $t$ b", "DO " + sp(4) + "a" + sp(13) + "b", "DO " + sp(4) + "a" + sp(13) + "b"},
		"inner other tag":     {"DO $t$ a $$ /* c */ $t$ b", "DO " + sp(3) + " a $$ /* c */ " + sp(3) + " b", "DO " + sp(3) + " a $$ /* c */ " + sp(3) + " b"},
		"dollar tags blanked": {"DO $$DELETE FROM x$$;", "DO " + sp(2) + "DELETE FROM x" + sp(2) + ";", "DO " + sp(2) + "DELETE FROM x" + sp(2) + ";"},
		// The same spans with no DO or CREATE before them are literals: norm keeps the bytes, the mask
		// hides the contents as 'x' and the tags as spaces.
		"dollar literal":              {"$$ 'a' -- c\nz $$", "$$ 'a' -- c\nz $$", sp(2) + xs(12) + sp(2)},
		"tagged literal":              {"$t$ a /* c */ $t$ b", "$t$ a /* c */ $t$ b", sp(3) + xs(11) + sp(3) + " b"},
		"literal inner other tag":     {"$t$ a $$ /* c */ $t$ b", "$t$ a $$ /* c */ $t$ b", sp(3) + xs(14) + sp(3) + " b"},
		"literal tags":                {"$$DELETE FROM x$$;", "$$DELETE FROM x$$;", sp(2) + xs(13) + sp(2) + ";"},
		"literal unterminated inside": {"$$ 'a /* c */ $$ d /* e */", "$$ 'a /* c */ $$ d" + sp(8), sp(2) + xs(12) + sp(2) + " d" + sp(8)},
		"literal comment opener":      {"$$ /* x $$", "$$ /* x $$", sp(2) + xs(6) + sp(2)},
		"literal semicolon":           {"SELECT $$a;b$$;", "SELECT $$a;b$$;", "SELECT " + sp(2) + xs(3) + sp(2) + ";"},
		"literal comment":             {"SELECT $$/*$$;", "SELECT $$/*$$;", "SELECT " + sp(2) + xs(2) + sp(2) + ";"},
		"empty literal":               {"SELECT $$$$;", "SELECT $$$$;", "SELECT " + sp(4) + ";"},
		"literal glued word":          {"SELECT $$a$$DELETE", "SELECT $$a$$DELETE", "SELECT " + sp(2) + "x" + sp(2) + "DELETE"},
		"vertical tab":                {"a\vb 'c\vd'", "a b 'c\vd'", "a b 'xxx'"},
		"comment in continuation":     {"E'a' -- c\n'\\' ' z", "E'a'" + sp(5) + "\n'\\' ' z", "E'x'" + sp(5) + "\n'xxx' z"},
		"comment-only line":           {"E'a'\n-- c\n'\\' ' z", "E'a'\n" + sp(4) + "\n'\\' ' z", "E'x'\n" + sp(4) + "\n'xxx' z"},
		"string continuation":         {"E'a'\n'\\' /* ';\nx;\n' */ '", "E'a'\n'\\' /* ';\nx;\n' */ '", "E'x'\n'xxxxxx';\nx;\n'xxxx'"},
		"no continuation":             {"'a' 'b' /* c */", "'a' 'b'        ", "'x' 'x'        "},
		"CR ends comment":             {"a -- b\rc", "a     \rc", "a     \rc"},
		"unterminated str":            {"a 'b /* c", "a 'b /* c", "a 'b /* c"},
		"unterminated $":              {"a $$ b /* c", "a $$ b /* c", "a $$ b /* c"},
		"body unterminated":           {"DO $$ 'a /* c */ $$ d /* e */", "DO " + sp(2) + " 'a /* c */ " + sp(2) + " d" + sp(8), "DO " + sp(2) + " 'a /* c */ " + sp(2) + " d" + sp(8)},
	}
	for name, c := range cases {
		norm, mask, err := lexSQL(c.in)
		if err != nil {
			t.Errorf("%s: unexpected error %v", name, err)
			continue
		}
		if norm != c.norm || mask != c.mask {
			t.Errorf("%s: lexSQL(%q)\n got norm %q mask %q\nwant norm %q mask %q", name, c.in, norm, mask, c.norm, c.mask)
		}
	}
	for _, in := range []string{"a /* b", "a /* b /* c */", "DO $$ /* x $$", "CREATE FUNCTION f() RETURNS void LANGUAGE sql AS $$ /* x $$", "SELECT 1; /* unterminated"} {
		if _, _, err := lexSQL(in); err == nil {
			t.Errorf("lexSQL(%q) returned no error for an unterminated comment", in)
		}
	}
}

// TestLexSQLDollarClassification pins which dollar spans are bodies (lexed as code, so the
// unterminated "/*" inside is an error) and which are literals (text, no error).
func TestLexSQLDollarClassification(t *testing.T) {
	bodies := []string{
		"DO $$/*$$",
		"do language plpgsql $$/*$$",
		"DO $$/*$$ LANGUAGE plpgsql",
		"DO LANGUAGE 'plpgsql' $d$/*$d$",
		"DO LANGUAGE \"plpgsql\" $$/*$$",
		"DO LANGUAGE 'plpg'\n'sql' $$/*$$",
		"DO LANGUAGE E'plpgsql' $$/*$$",
		"DO /* c */ LANGUAGE plpgsql -- c\n $$/*$$",
		"create or replace function f() returns void as $$/*$$",
		"CREATE /* c */ OR REPLACE FUNCTION f() RETURNS void AS -- c\n $$/*$$ LANGUAGE sql",
		"CREATE PROCEDURE p() LANGUAGE plpgsql AS $$/*$$",
		"CREATE FUNCTION f(a text DEFAULT 'x') RETURNS void LANGUAGE sql SET search_path = public AS $$/*$$",
		"SELECT 1; DO $$/*$$",
		// Inside a body a statement also starts after BEGIN, THEN, ELSE or LOOP.
		"DO $$ CREATE FUNCTION g() RETURNS void AS $f$/*$f$ $$",
		"DO $$ BEGIN CREATE FUNCTION g() RETURNS void AS $f$/*$f$; END $$",
		"DO $$ BEGIN IF x THEN CREATE FUNCTION g() RETURNS void AS $f$/*$f$; END IF; END $$",
		"DO $$ BEGIN IF x THEN NULL; ELSE DO $d$/*$d$; END IF; END $$",
		"DO $$ BEGIN LOOP DO $d$/*$d$; END LOOP; END $$",
		// The body's statement start is relative to the body, not inherited from the outer text.
		"SELECT 1; DO $$ BEGIN DO $inner$/*$inner$; END $$",
		// A SQL-standard routine body: its first statement leads after BEGIN ATOMIC.
		"CREATE PROCEDURE p() LANGUAGE SQL BEGIN ATOMIC DO $$/*$$; END",
	}
	for _, in := range bodies {
		if _, _, err := lexSQL(in); err == nil {
			t.Errorf("lexSQL(%q): want an unterminated-comment error from a body", in)
		}
	}
	literals := []string{
		"SELECT $$/*$$;",
		"SELECT $x$/*$x$;",
		"$$ /* x $$",
		"SELECT $$/*$$; DELETE FROM run_usage;",
		"CREATE FUNCTION f(a text DEFAULT $$/*$$) RETURNS void LANGUAGE sql AS $$ SELECT 1 $$;",
		// CREATE / DO not leading the statement, EXECUTE, and AS inside parentheses.
		"SELECT create function AS $$/*$$;",
		"SELECT begin create function AS $$/*$$;",
		"SELECT 1 FROM t loop DO $$/*$$;",
		"SELECT atomic DO $$/*$$;",
		"SELECT execute $q$/*$q$;",
		"DO $$ BEGIN PERFORM create function AS $q$/*$q$; END $$;",
		"DO $$ BEGIN EXECUTE $q$/*$q$ || '*/ SELECT 1'; END $$;",
		"CREATE FUNCTION f() RETURNS void LANGUAGE sql SET x = (SELECT 1 AS $q$/*$q$) AS $$ SELECT 1 $$;",
	}
	for _, in := range literals {
		if _, _, err := lexSQL(in); err != nil {
			t.Errorf("lexSQL(%q): unexpected error %v for a dollar literal", in, err)
		}
	}
	// lexSQLFrom: a span opening before the statement start is a literal; one after it leads.
	if _, _, err := lexSQLFrom(" X :exec $$/*$$\nSELECT 1;", 16); err != nil {
		t.Errorf("lexSQLFrom: span before the statement start: unexpected error %v", err)
	}
	if _, _, err := lexSQLFrom(" X :exec\nDO $$/*$$", 9); err == nil {
		t.Error("lexSQLFrom: DO on the statement-start line: want a body error")
	}
	// lexSQLAllBodies lexes every span as code.
	if _, _, err := lexSQLAllBodies("SELECT $$/*$$;"); err == nil {
		t.Error("lexSQLAllBodies(\"SELECT $$/*$$;\"): want the body error")
	}
}
