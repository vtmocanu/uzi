package uzidocs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The operator procedure "Before rolling back an image (organization-funded evals)" (issue #4900) is
// written twice on purpose: in docs/providers.md, which `uzi docs` ships, and in the ADR-4324 amendment,
// which records why. The ADR calls its copy a copy to keep in step, so this test holds it to that: the first fenced
// sql block and the whole prose of the subsection must be byte-identical in both. It reads the ADR across
// the module boundary the way TestEmbeddedDocsMatchSource reads docs/, so it is cache-invisible and runs
// under -count=1. Every way of not finding the subsection fails the test; none skips it.

const preRollbackTitle = "Before rolling back an image (organization-funded evals)"

var (
	errPreRollbackHeadingMissing    = errors.New("heading missing")
	errPreRollbackHeadingDuplicated = errors.New("heading appears more than once")
	errPreRollbackNoSQLBlock        = errors.New("no sql block between the heading and the next heading of the same or a higher level")
	errPreRollbackFenceUnclosed     = errors.New("a code fence in the subsection is never closed")
	errPreRollbackEmptySQLBlock     = errors.New("the sql block is empty")
)

// preRollbackSection is one copy of the subsection.
type preRollbackSection struct {
	// body is every line after the heading line, up to (not including) the next heading of the same or a
	// higher level, joined with "\n" and otherwise untouched.
	body string
	// sql is the content of the first ```sql block in the body, between its fences, untouched.
	sql string
}

// markdownFence reports a line that opens or closes a fenced code block.
func markdownFence(line string) bool { return strings.HasPrefix(strings.TrimSpace(line), "```") }

// atxHeading parses a heading line that starts in column 0 (`#` to `######`, then a space).
func atxHeading(line string) (level int, title string, ok bool) {
	for level < len(line) && line[level] == '#' {
		level++
	}
	if level == 0 || level > 6 || level == len(line) || (line[level] != ' ' && line[level] != '\t') {
		return 0, "", false
	}
	return level, strings.TrimSpace(line[level:]), true
}

// extractPreRollbackSection finds the one heading titled preRollbackTitle, at any level, and returns its
// subsection. A heading inside a code fence, or the title mentioned in running text such as a link, is not
// the heading. The subsection ends at the next heading of the same or a higher level, so a deeper heading
// inside it does not end it.
func extractPreRollbackSection(markdown string) (preRollbackSection, error) {
	lines := strings.Split(markdown, "\n")
	at, level, inFence := -1, 0, false
	for i, line := range lines {
		if markdownFence(line) {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		l, title, ok := atxHeading(line)
		if !ok || title != preRollbackTitle {
			continue
		}
		if at >= 0 {
			return preRollbackSection{}, fmt.Errorf("%w (lines %d and %d)", errPreRollbackHeadingDuplicated, at+1, i+1)
		}
		at, level = i, l
	}
	if at < 0 {
		return preRollbackSection{}, fmt.Errorf("%w: no heading titled %q", errPreRollbackHeadingMissing, preRollbackTitle)
	}
	end, inFence := len(lines), false
	for i := at + 1; i < len(lines); i++ {
		if markdownFence(lines[i]) {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		if l, _, ok := atxHeading(lines[i]); ok && l <= level {
			end = i
			break
		}
	}
	body := lines[at+1 : end]
	sql, err := firstSQLBlock(body)
	if err != nil {
		return preRollbackSection{}, err
	}
	return preRollbackSection{body: strings.Join(body, "\n"), sql: sql}, nil
}

// firstSQLBlock returns the content of the first ```sql fence in lines, skipping fences of other kinds.
func firstSQLBlock(lines []string) (string, error) {
	for i := 0; i < len(lines); i++ {
		opening := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(opening, "```") {
			continue
		}
		var block []string
		closed := false
		for i++; i < len(lines); i++ {
			if strings.TrimSpace(lines[i]) == "```" {
				closed = true
				break
			}
			block = append(block, lines[i])
		}
		if !closed {
			return "", errPreRollbackFenceUnclosed
		}
		if opening != "```sql" {
			continue
		}
		sql := strings.Join(block, "\n")
		if strings.TrimSpace(sql) == "" {
			return "", errPreRollbackEmptySQLBlock
		}
		return sql, nil
	}
	return "", errPreRollbackNoSQLBlock
}

// firstDifference names the first line at which two texts differ, so a failure stays small however long
// the texts are.
func firstDifference(adr, docs string) string {
	clip := func(s string) string {
		if r := []rune(s); len(r) > 120 {
			return string(r[:120]) + "..."
		}
		return s
	}
	a, d := strings.Split(adr, "\n"), strings.Split(docs, "\n")
	for i := 0; i < len(a) || i < len(d); i++ {
		var left, right string
		if i < len(a) {
			left = a[i]
		}
		if i < len(d) {
			right = d[i]
		}
		if i >= len(a) || i >= len(d) || left != right {
			return fmt.Sprintf("first difference at line %d of the compared text (the ADR has %d lines, the docs %d):\n  adr:  %q\n  docs: %q",
				i+1, len(a), len(d), clip(left), clip(right))
		}
	}
	return "the texts are equal"
}

func TestPreRollbackCheckADRMatchesDocs(t *testing.T) {
	const fence = "```"
	// section builds a markdown document from lines.
	section := func(lines ...string) string { return strings.Join(lines, "\n") + "\n" }

	// The guard must not pass vacuously: a copy it cannot read is a failure, whatever the cause.
	t.Run("extractor fails closed", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			markdown string
			want     error
		}{
			{"no heading at all", section("# Page", "", "text", fence+"sql", "SELECT 1;", fence), errPreRollbackHeadingMissing},
			{"title only in running text", section("# Page", "", "See ["+preRollbackTitle+"](#anchor).", fence+"sql", "SELECT 1;", fence), errPreRollbackHeadingMissing},
			{"title only inside a code fence", section("# Page", fence+"text", "### "+preRollbackTitle, fence, fence+"sql", "SELECT 1;", fence), errPreRollbackHeadingMissing},
			{"heading with extra words", section("### "+preRollbackTitle+" now", fence+"sql", "SELECT 1;", fence), errPreRollbackHeadingMissing},
			{"duplicated heading, same level", section("### "+preRollbackTitle, fence+"sql", "SELECT 1;", fence, "### "+preRollbackTitle, fence+"sql", "SELECT 1;", fence), errPreRollbackHeadingDuplicated},
			{"duplicated heading, other level", section("### "+preRollbackTitle, fence+"sql", "SELECT 1;", fence, "#### "+preRollbackTitle, fence+"sql", "SELECT 1;", fence), errPreRollbackHeadingDuplicated},
			{"no block before the next heading", section("### "+preRollbackTitle, "", "prose only", "", "## Next", "more"), errPreRollbackNoSQLBlock},
			{"no block before the end of the file", section("### "+preRollbackTitle, "", "prose only"), errPreRollbackNoSQLBlock},
			{"block only after the next heading of the same level", section("### "+preRollbackTitle, "prose", "### Next", fence+"sql", "SELECT 1;", fence), errPreRollbackNoSQLBlock},
			{"block only after the next heading of a higher level", section("#### "+preRollbackTitle, "prose", "## Next", fence+"sql", "SELECT 1;", fence), errPreRollbackNoSQLBlock},
			{"only a fence of another kind", section("### "+preRollbackTitle, fence+"text", "SELECT 1;", fence, fence, "SELECT 2;", fence), errPreRollbackNoSQLBlock},
			{"empty sql block", section("### "+preRollbackTitle, fence+"sql", "", fence), errPreRollbackEmptySQLBlock},
			{"unclosed fence", section("### "+preRollbackTitle, fence+"sql", "SELECT 1;"), errPreRollbackFenceUnclosed},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got, err := extractPreRollbackSection(tc.markdown)
				if !errors.Is(err, tc.want) {
					t.Fatalf("extract error = %v (section %+v), want %v", err, got, tc.want)
				}
			})
		}
	})

	// The extractor must also accept what the two real files look like, or the guard would fail for the wrong reason.
	t.Run("extractor reads either heading level", func(t *testing.T) {
		const sql = "SELECT 1\n  FROM t;"
		for _, heading := range []string{"### " + preRollbackTitle, "#### " + preRollbackTitle + "  "} {
			markdown := section("# Page", "intro mentions ["+preRollbackTitle+"](#x) in a link.", heading, "",
				"1. step", fence+"text", "# a comment in a fence, not a heading", fence, "##### deeper heading", fence+"sql", "SELECT 1", "  FROM t;", fence,
				"", "closing prose", "### Next", fence+"sql", "SELECT 2;", fence)
			got, err := extractPreRollbackSection(markdown)
			if err != nil {
				t.Fatalf("%q: %v", heading, err)
			}
			if got.sql != sql {
				t.Errorf("%q: sql = %q, want %q", heading, got.sql, sql)
			}
			if !strings.Contains(got.body, "closing prose") || strings.Contains(got.body, "SELECT 2") || strings.Contains(got.body, "Next") {
				t.Errorf("%q: the body does not stop at the next heading of the same level: %q", heading, got.body)
			}
		}
	})

	t.Run("adr copy equals docs copy", func(t *testing.T) {
		const adrFile = "adr/4324-admin-shared-providers.md"
		raw, err := os.ReadFile(filepath.Join("..", "..", "..", filepath.FromSlash(adrFile)))
		if err != nil {
			t.Fatalf("read %s across the module boundary: %v", adrFile, err)
		}
		adr, err := extractPreRollbackSection(string(raw))
		if err != nil {
			t.Fatalf("%s: %v", adrFile, err)
		}
		doc, ok := Get("providers")
		if !ok {
			t.Fatal("the providers doc is not in the embedded docs corpus")
		}
		docs, err := extractPreRollbackSection(doc.Body)
		if err != nil {
			t.Fatalf("docs/providers.md (embedded copy): %v", err)
		}
		if adr.sql != docs.sql {
			t.Errorf("the pre-rollback sql block in %s differs from docs/providers.md; update both together.\n%s", adrFile, firstDifference(adr.sql, docs.sql))
		}
		if adr.body != docs.body {
			t.Errorf("the pre-rollback subsection prose in %s differs from docs/providers.md; update both together.\n%s", adrFile, firstDifference(adr.body, docs.body))
		}
	})
}
