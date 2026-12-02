// Package holdoutjunit extracts assertion evidence from bounded JUnit XML.
package holdoutjunit

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"regexp"
	"unicode/utf8"
)

// MaxReportBytes is the inclusive limit on the report as read.
const MaxReportBytes = 64 << 10

// Evidence is the outcome of the declared testcase in a valid report.
type Evidence string

const (
	Passed Evidence = "passed"
	Failed Evidence = "failed"
)

var (
	// ErrInvalidReport covers unreadable reports and reports without usable evidence.
	ErrInvalidReport = errors.New("invalid holdout JUnit report")
	// ErrReportTooLarge indicates that the reader supplied more than MaxReportBytes.
	ErrReportTooLarge = errors.New("holdout JUnit report exceeds 64 KiB")

	xmlDeclaration = regexp.MustCompile(`^<\?xml[ \t\r\n]+version[ \t\r\n]*=[ \t\r\n]*("1\.0"|'1\.0')([ \t\r\n]+encoding[ \t\r\n]*=[ \t\r\n]*("(?i:utf-8)"|'(?i:utf-8)'))?([ \t\r\n]+standalone[ \t\r\n]*=[ \t\r\n]*("(yes|no)"|'(yes|no)'))?[ \t\r\n]*\?>$`)
	// Require whitespace between attributes, which encoding/xml does not enforce.
	startTag = regexp.MustCompile(`^<[^ \t\r\n/=>]+([ \t\r\n]+[^ \t\r\n/=>]+[ \t\r\n]*=[ \t\r\n]*("[^"]*"|'[^']*'))*[ \t\r\n]*/?>$`)
)

// Parse reads at most MaxReportBytes+1 bytes and requires exactly one testcase
// whose classname and name, joined by a dot, equal declared. It returns empty
// evidence on error. The caller checks that evidence agrees with the test
// command's exit status.
func Parse(report io.Reader, declared string) (Evidence, error) {
	data, err := io.ReadAll(io.LimitReader(report, MaxReportBytes+1))
	if len(data) > MaxReportBytes {
		return "", ErrReportTooLarge
	}
	if err != nil || !utf8.Valid(data) {
		return "", ErrInvalidReport
	}
	// encoding/xml does not check characters inside comments and some
	// processing instructions. Check the bounded original input first.
	for _, r := range string(data) {
		if (r < 0x20 && r != '\t' && r != '\n' && r != '\r') || r == 0xfffe || r == 0xffff {
			return "", ErrInvalidReport
		}
	}

	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	decoder := xml.NewDecoder(bytes.NewReader(data))
	var stack []string
	var foundRoot, selected bool
	var evidence Evidence
	for {
		start := decoder.InputOffset()
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", ErrInvalidReport
		}

		var parent string
		if len(stack) != 0 {
			parent = stack[len(stack)-1]
		}
		switch token := token.(type) {
		case xml.Directive:
			return "", ErrInvalidReport
		case xml.ProcInst:
			if start != 0 || !xmlDeclaration.Match(data[:decoder.InputOffset()]) {
				return "", ErrInvalidReport
			}
		case xml.StartElement:
			name := token.Name.Local
			if token.Name.Space != "" || !allowedChild(parent, name) ||
				!startTag.Match(data[start:decoder.InputOffset()]) {
				return "", ErrInvalidReport
			}
			if parent == "" {
				if foundRoot {
					return "", ErrInvalidReport
				}
				foundRoot = true
			}
			attrs := make(map[string]string, len(token.Attr))
			for _, attr := range token.Attr {
				if _, duplicate := attrs[attr.Name.Local]; duplicate || attr.Name.Space != "" || attr.Name.Local == "xmlns" {
					return "", ErrInvalidReport
				}
				attrs[attr.Name.Local] = attr.Value
			}
			if name == "testcase" {
				class, caseName := attrs["classname"], attrs["name"]
				selected = class != "" && caseName != "" && class+"."+caseName == declared
				if selected {
					if evidence != "" {
						return "", ErrInvalidReport
					}
					evidence = Passed
				}
			}
			if parent == "testcase" && name == "error" {
				return "", ErrInvalidReport
			}
			if parent == "testcase" && selected {
				switch name {
				case "skipped":
					return "", ErrInvalidReport
				case "failure":
					evidence = Failed
				}
			}
			stack = append(stack, name)
		case xml.EndElement:
			if token.Name.Local == "testcase" {
				selected = false
			}
			stack = stack[:len(stack)-1]
		case xml.CharData:
			switch parent {
			case "", "testsuites", "testsuite", "testcase", "properties":
				if len(bytes.Trim(data[start:decoder.InputOffset()], " \t\r\n")) != 0 {
					return "", ErrInvalidReport
				}
			}
		}
	}
	if evidence == "" || len(stack) != 0 {
		return "", ErrInvalidReport
	}
	return evidence, nil
}

func allowedChild(parent, child string) bool {
	switch parent {
	case "":
		return child == "testsuites" || child == "testsuite"
	case "testsuites":
		return child == "testsuite"
	case "testsuite":
		switch child {
		case "testsuite", "testcase", "properties", "system-out", "system-err":
			return true
		}
	case "testcase":
		switch child {
		case "failure", "error", "skipped", "properties", "system-out", "system-err":
			return true
		}
	case "properties":
		return child == "property"
	}
	return false
}
