package holdoutjunit_test

import (
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/holdoutjunit"
)

const (
	declared = "pkg.Suite.regression"
	testcase = `<testcase classname="pkg.Suite" name="regression"/>`
	report   = `<testsuite>` + testcase + `</testsuite>`
)

func TestParseEvidence(t *testing.T) {
	for _, tc := range []struct {
		name string
		xml  string
		want holdoutjunit.Evidence
	}{
		{"single suite", report, holdoutjunit.Passed},
		{"nested suite and unrelated failure", `<?xml version="1.0" encoding="UTF-8"?>
<testsuites><testsuite failures="1"><testcase classname="pkg.Suite" name="regression-extra"><failure/></testcase>
<testsuite><testcase classname="pkg.Suite" name="regressio&#110;"><system-out><![CDATA[<failure/>]]></system-out></testcase></testsuite>
</testsuite></testsuites>`, holdoutjunit.Passed},
		{"case failure wins over suite counts", `<testsuite failures="0">
<testcase classname="pkg.Suite" name="regression"><failure message="private">expected &lt; actual</failure></testcase>
</testsuite>`, holdoutjunit.Failed},
		{"UTF-8 BOM", "\xef\xbb\xbf" + report, holdoutjunit.Passed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := holdoutjunit.Parse(strings.NewReader(tc.xml), declared)
			if err != nil || got != tc.want {
				t.Fatalf("Parse() = (%q, %v), want (%q, nil)", got, err, tc.want)
			}
		})
	}
}

func TestParseRejectsInvalidEvidence(t *testing.T) {
	for _, tc := range []struct {
		name string
		xml  string
	}{
		{"empty report", ""},
		{"zero cases", "<testsuites/>"},
		{"missing named case", strings.Replace(report, "regression", "Regression", 1)},
		{"missing classname", `<testsuite><testcase name="pkg.Suite.regression"/></testsuite>`},
		{"duplicate case", "<testsuite>" + testcase + testcase + "</testsuite>"},
		{"ambiguous dotted names", "<testsuite>" + testcase + `<testcase classname="pkg" name="Suite.regression"/></testsuite>`},
		{"skipped", `<testsuite><testcase classname="pkg.Suite" name="regression"><skipped/></testcase></testsuite>`},
		{"error and failure", `<testsuite><testcase classname="pkg.Suite" name="regression"><failure/><error/></testcase></testsuite>`},
		{"truncated", "<testsuite>" + testcase},
		{"mismatched element", "<testsuite>" + testcase + "</testsuites>"},
		{"multiple roots", report + "<testsuite/>"},
		{"trailing text", report + "private-diagnostic"},
		{"invalid UTF-8", "<testsuite>" + testcase + "<system-out>\xff</system-out></testsuite>"},
		{"duplicate attribute", `<testsuite><testcase classname="pkg.Suite" name="regression" name="private"/></testsuite>`},
		{"adjacent attributes", `<testsuite><testcase classname="pkg.Suite"name="regression"/></testsuite>`},
		{"raw opening bracket in attribute", strings.Replace(report, "<testsuite>", `<testsuite name="<">`, 1)},
		{"CDATA terminator in text", "<testsuite>" + testcase + "<system-out>]]></system-out></testsuite>"},
		{"invalid comment", "<!--invalid--comment-->" + report},
		{"forbidden XML character in comment", "<!--before\x00after-->" + report},
		{"invalid UTF-8 in comment", "<!--before\xffafter-->" + report},
		{"nested testcase in output", "<testsuite><system-out>" + testcase + "</system-out></testsuite>"},
		{"namespaced result marker", `<testsuite><testcase classname="pkg.Suite" name="regression"><x:failure/></testcase></testsuite>`},
		{"external DTD", `<!DOCTYPE testsuite SYSTEM "file:///private-diagnostic">` + report},
		{"external stylesheet", `<?xml-stylesheet href="https://example.invalid/private"?>` + report},
		{"external include", strings.Replace(report, "</testsuite>", `<include xmlns="http://www.w3.org/2001/XInclude" href="file:///private-diagnostic"/></testsuite>`, 1)},
		{"undeclared entity", strings.Replace(report, "regression", "&private-diagnostic;", 1)},
		{"invalid XML declaration", `<?xml private="diagnostic"?>` + report},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := holdoutjunit.Parse(strings.NewReader(tc.xml), declared)
			if got != "" || err != holdoutjunit.ErrInvalidReport {
				t.Fatalf("Parse() = (%q, %v), want empty evidence and ErrInvalidReport", got, err)
			}
		})
	}
}

func TestParseRejectsErrorInAnotherCase(t *testing.T) {
	report := `<testsuite><testcase classname="suite.Case" name="test"><failure/></testcase><testcase classname="suite.Case" name="other"><error/></testcase></testsuite>`
	if _, err := holdoutjunit.Parse(strings.NewReader(report), "suite.Case.test"); err != holdoutjunit.ErrInvalidReport {
		t.Fatalf("got %v, want invalid report", err)
	}
}

func TestParseBoundsActualBytes(t *testing.T) {
	const limit = 64 * 1024
	padding := limit - len(report)
	exact := report + strings.Repeat(" ", padding)
	if got, err := holdoutjunit.Parse(strings.NewReader(exact), declared); got != holdoutjunit.Passed || err != nil {
		t.Fatalf("Parse() at byte limit = (%q, %v)", got, err)
	}

	oversized := strings.NewReader(exact + strings.Repeat(" ", 100))
	if got, err := holdoutjunit.Parse(oversized, declared); got != "" || err != holdoutjunit.ErrReportTooLarge {
		t.Fatalf("Parse() above byte limit = (%q, %v)", got, err)
	}
	if got := oversized.Len(); got != 99 {
		t.Fatalf("remaining bytes = %d, want 99", got)
	}

	prefix := "<system-out>"
	suffix := "</system-out></testsuite>"
	multibyte := "<testsuite>" + testcase + prefix + strings.Repeat("é", limit/2) + suffix
	if got, err := holdoutjunit.Parse(strings.NewReader(multibyte), declared); got != "" || err != holdoutjunit.ErrReportTooLarge {
		t.Fatalf("Parse() above byte limit with multibyte content = (%q, %v)", got, err)
	}
}

func TestParseRedactsReadFailureAfterValidPrefix(t *testing.T) {
	reader := io.MultiReader(strings.NewReader(report), failingReader{})
	got, err := holdoutjunit.Parse(reader, declared)
	if got != "" || err != holdoutjunit.ErrInvalidReport {
		t.Fatalf("Parse() = (%q, %v), want empty evidence and ErrInvalidReport", got, err)
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) {
	return 0, errors.New("private reader diagnostic")
}
