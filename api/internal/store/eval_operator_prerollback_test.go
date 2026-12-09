package store_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/uzidocs"
)

// The documented pre-rollback check for organization-funded evals (issue #4900) lives in
// docs/providers.md as one fenced SQL block under a fixed heading. The live-DB test runs that very text
// against real Postgres, and the migration shape test reads the reviewer-pin predicates out of it, so
// neither can drift from what an operator copies. This file reads the block from the embedded mirror
// (what `uzi docs` ships) and fails, never skips, when it cannot be found.

const operatorPreRollbackHeading = "#### Before rolling back an image (organization-funded evals)"

// extractPreRollbackSQL returns the first ```sql block after the one heading line, before the next
// heading, as a single statement.
func extractPreRollbackSQL(markdown, heading string) (string, error) {
	lines := strings.Split(markdown, "\n")
	at := -1
	for i, line := range lines {
		if strings.TrimRight(line, " \t\r") == heading {
			if at >= 0 {
				return "", fmt.Errorf("the heading %q appears more than once (lines %d and %d)", heading, at+1, i+1)
			}
			at = i
		}
	}
	if at < 0 {
		return "", fmt.Errorf("the heading %q is missing", heading)
	}
	for i := at + 1; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		if strings.HasPrefix(trimmed, "```") {
			isSQL := trimmed == "```sql"
			var body []string
			closed := false
			for i++; i < len(lines); i++ {
				if strings.TrimSpace(lines[i]) == "```" {
					closed = true
					break
				}
				body = append(body, lines[i])
			}
			if !closed {
				return "", errors.New("a code fence after the heading is never closed")
			}
			if !isSQL {
				continue // another fenced block (its lines are not headings): keep looking
			}
			sql := strings.TrimSpace(strings.Join(body, "\n"))
			if sql == "" {
				return "", errors.New("the sql block under the heading is empty")
			}
			if strings.Count(sql, ";") != 1 || !strings.HasSuffix(sql, ";") {
				return "", errors.New("the sql block is not exactly one statement ending in its only semicolon")
			}
			return sql, nil
		}
		if strings.HasPrefix(trimmed, "#") {
			return "", fmt.Errorf("no sql block between the heading and the next heading %q", trimmed)
		}
	}
	return "", errors.New("no sql block follows the heading")
}

// preRollbackSQL returns the documented check, failing the test when it cannot be extracted.
func preRollbackSQL(t *testing.T) string {
	t.Helper()
	return documentedPreRollbackSQL(t, operatorPreRollbackHeading)
}

func documentedPreRollbackSQL(t *testing.T, heading string) string {
	t.Helper()
	doc, ok := uzidocs.Get("providers")
	if !ok {
		t.Fatal("the providers doc is not in the embedded docs corpus")
	}
	sql, err := extractPreRollbackSQL(doc.Body, heading)
	if err != nil {
		t.Fatalf("docs/providers.md: %v", err)
	}
	return sql
}

// reviewerPinPredicates returns the predicates of the check's operator_reviewer_pin branch: the text of
// each WHERE and OR line, in order.
func reviewerPinPredicates(sql string) ([]string, error) {
	start := strings.Index(sql, "'operator_reviewer_pin'")
	if start < 0 {
		return nil, errors.New("the check has no operator_reviewer_pin branch")
	}
	branch := sql[start:]
	if end := strings.Index(branch, "UNION ALL"); end >= 0 {
		branch = branch[:end]
	}
	var out []string
	for _, line := range strings.Split(branch, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "WHERE "):
			out = append(out, strings.TrimPrefix(line, "WHERE "))
		case strings.HasPrefix(line, "OR "):
			out = append(out, strings.TrimPrefix(line, "OR "))
		}
	}
	if len(out) == 0 {
		return nil, errors.New("the operator_reviewer_pin branch has no WHERE or OR line")
	}
	return out, nil
}

// preRollbackReviewerPinPredicates is reviewerPinPredicates over the documented check, failing the test
// when the branch cannot be read or does not look at both pin locations.
func preRollbackReviewerPinPredicates(t *testing.T) []string {
	t.Helper()
	preds, err := reviewerPinPredicates(preRollbackSQL(t))
	if err != nil {
		t.Fatalf("docs/providers.md: %v", err)
	}
	if len(preds) != 2 {
		t.Fatalf("the operator_reviewer_pin branch has %d predicates %q, want the lead pin and the cross_binding pin", len(preds), preds)
	}
	for _, p := range preds {
		if !strings.Contains(p, "grade_config") || !strings.Contains(p, "provider_key_mode") || !strings.Contains(p, "'operator_key'") {
			t.Fatalf("predicate %q does not read grade_config provider_key_mode against operator_key", p)
		}
	}
	return preds
}

// TestEvalOperatorPreRollbackCheckDocBlock needs no database: the documented block is found exactly as
// the live-DB test finds it, is one statement, names every blocker, and the extraction fails closed on a
// doc that lost or duplicated the heading, lost the block, or grew a second statement.
func TestEvalOperatorPreRollbackCheckDocBlock(t *testing.T) {
	sql := preRollbackSQL(t)
	if !strings.HasPrefix(strings.ToUpper(sql), "SELECT") {
		t.Errorf("the check does not begin with SELECT: %.60q", sql)
	}
	for _, want := range []string{"'operator_candidate'", "'operator_reviewer_pin'", "'nonterminal_operator_' || r.kind"} {
		if !strings.Contains(sql, want) {
			t.Errorf("the documented check lacks %s", want)
		}
	}
	for _, kind := range []string{"'eval_trial'", "'eval_grade'"} {
		if !strings.Contains(sql, kind) {
			t.Errorf("the documented check never reads %s runs", kind)
		}
	}
	preds := preRollbackReviewerPinPredicates(t)
	if !slices.ContainsFunc(preds, func(p string) bool { return strings.Contains(p, "'cross_binding'") }) {
		t.Errorf("no operator_reviewer_pin predicate reads cross_binding: %q", preds)
	}

	const block = "```sql\nSELECT 1;\n```\n"
	for _, c := range []struct {
		name, doc string
		wantSQL   string // empty: the extraction must fail
	}{
		{"one heading and one block", operatorPreRollbackHeading + "\n\ntext\n\n" + block, "SELECT 1;"},
		{"a block before the heading is not the check", "```sql\nSELECT 0;\n```\n" + operatorPreRollbackHeading + "\n" + block, "SELECT 1;"},
		{"a block of another language is skipped", operatorPreRollbackHeading + "\n```bash\n# not a heading\nls\n```\n" + block, "SELECT 1;"},
		{"the heading is missing", "#### Another heading\n" + block, ""},
		{"the heading is duplicated", operatorPreRollbackHeading + "\n" + block + operatorPreRollbackHeading + "\n" + block, ""},
		{"the next heading comes first", operatorPreRollbackHeading + "\ntext\n## Next\n" + block, ""},
		{"there is no block", operatorPreRollbackHeading + "\ntext only\n", ""},
		{"the block is never closed", operatorPreRollbackHeading + "\n```sql\nSELECT 1;\n", ""},
		{"a second statement", operatorPreRollbackHeading + "\n```sql\nSELECT 1;\nSELECT 2;\n```\n", ""},
		{"a statement before the last", operatorPreRollbackHeading + "\n```sql\nSELECT 1; SELECT 2;\n```\n", ""},
		{"a statement before an unterminated last", operatorPreRollbackHeading + "\n```sql\nSELECT 1; SELECT 2\n```\n", ""},
		{"no terminating semicolon", operatorPreRollbackHeading + "\n```sql\nSELECT 1\n```\n", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := extractPreRollbackSQL(c.doc, operatorPreRollbackHeading)
			switch {
			case c.wantSQL == "" && err == nil:
				t.Errorf("extracted %q from a doc that must be refused", got)
			case c.wantSQL != "" && (err != nil || got != c.wantSQL):
				t.Errorf("extracted %q, %v; want %q", got, err, c.wantSQL)
			}
		})
	}
}
