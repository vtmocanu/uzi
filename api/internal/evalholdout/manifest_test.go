package evalholdout_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/evalholdout"
)

func TestParsePreservesExactAssertionAndAllowsTestSource(t *testing.T) {
	for _, assertion := range []string{".Class.method", "Class..method", "Class.method."} {
		m := sample()
		m.Assertion = assertion
		m.Files[0].Path = "suite/requirements_test.go"
		m.Files[1].Path = "suite/constraints_test.go"
		got, err := evalholdout.Parse(strings.NewReader(string(encode(t, m))))
		if err != nil || got.Assertion != assertion {
			t.Fatalf("parse assertion %q: got %q, %v", assertion, got.Assertion, err)
		}
	}
}

func sample() evalholdout.Manifest {
	return evalholdout.Manifest{
		Version:     1,
		ImageDigest: "sha256:" + strings.Repeat("a", 64),
		Assertion:   "example.Sample.TestExact[unicode-é]",
		BuildArgv:   []string{"go", "build", "./..."},
		TestArgv:    []string{"test-runner", "--report", evalholdout.ReportPathPlaceholder, ""},
		Files: []evalholdout.Overlay{
			{Path: "suite/z_test.go", Content: "package suite\n"},
			{Path: "suite/é_test.go", Content: ""},
			{Path: "suite/a_test.go", Content: "package suite\n// 日本語\n"},
		},
	}
}

func encode(t *testing.T, m evalholdout.Manifest) string {
	t.Helper()
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestParseCanonicalManifest(t *testing.T) {
	want := sample()
	raw := encode(t, want)
	got, err := evalholdout.Parse(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	want.Files = []evalholdout.Overlay{want.Files[2], want.Files[0], want.Files[1]}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parsed manifest = %#v, want %#v", got, want)
	}
	roundTrip, err := evalholdout.Parse(strings.NewReader(encode(t, got)))
	if err != nil || !reflect.DeepEqual(roundTrip, got) {
		t.Fatalf("canonical manifest round trip failed: %v", err)
	}
}

func requireFailure(t *testing.T, raw string, want evalholdout.Failure) {
	t.Helper()
	got, err := evalholdout.Parse(strings.NewReader(raw))
	var failure evalholdout.Failure
	if !errors.As(err, &failure) || failure != want || err.Error() != want.Error() {
		t.Fatalf("error = %v, want typed code %v", err, want)
	}
	if !reflect.DeepEqual(got, evalholdout.Manifest{}) {
		t.Fatal("validation returned a partial bundle")
	}
}

func TestParseRejectsNonManifestJSON(t *testing.T) {
	raw := encode(t, sample())
	for _, tc := range []struct {
		name string
		json string
	}{
		{"duplicate member", strings.Replace(raw, `"version":1`, `"version":1,"version":1`, 1)},
		{"case variant", strings.Replace(raw, `"version":1`, `"Version":1`, 1)},
		{"extra object", raw + "{}"},
		{"unknown field", strings.Replace(raw, `"version":1`, `"version":1,"private sentinel":1`, 1)},
		{"symlink target", strings.Replace(raw, `"content":""`, `"content":"","target":"private sentinel"`, 1)},
		{"special type", strings.Replace(raw, `"content":""`, `"content":"","type":"fifo"`, 1)},
		{"file mode", strings.Replace(raw, `"content":""`, `"content":"","mode":4096`, 1)},
		{"object content", strings.Replace(raw, `"content":""`, `"content":{}`, 1)},
		{"invalid UTF-8", strings.Replace(raw, `"content":""`, `"content":"`+"\xff"+`"`, 1)},
		{"unpaired high surrogate", strings.Replace(raw, `"content":""`, `"content":"\ud800"`, 1)},
		{"unpaired low surrogate", strings.Replace(raw, `"content":""`, `"content":"\udfff"`, 1)},
		{"null manifest", "null"},
	} {
		t.Run(tc.name, func(t *testing.T) { requireFailure(t, tc.json, evalholdout.ErrJSON) })
	}
	requireFailure(t, strings.Replace(raw, `"content":""`, `"content":null`, 1), evalholdout.ErrFiles)
	requireFailure(t, raw[:len(raw)-1], evalholdout.ErrJSON)
	requireFailure(t, strings.Replace(raw, `"--report","`+evalholdout.ReportPathPlaceholder+`"`, `"--report",null`, 1), evalholdout.ErrArgv)
}

func TestParseSurrogatePairAndLiteralEscape(t *testing.T) {
	raw := strings.Replace(encode(t, sample()), `"content":""`, `"content":"\ud83d\ude00 \\ud800"`, 1)
	got, err := evalholdout.Parse(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if got.Files[2].Content != `😀 \ud800` {
		t.Fatalf("decoded content = %q", got.Files[2].Content)
	}
}

func TestParseRejectsUnsafeFields(t *testing.T) {
	for _, path := range []string{
		".", "..", "/root", "../file", "test/../file", "test/./file",
		"test//file", "test/", `test\file`, "C:drive", "test/aux.txt", "test/dir./file",
		"test/a\x00b", "test/a\u202eb", "test/a\nb", "test/a\u2028b",
	} {
		m := sample()
		m.Files[0].Path = path
		requireFailure(t, encode(t, m), evalholdout.ErrPath)
	}
	for _, path := range []string{
		".git/config", "test/.cargo/config.toml", "test/Go.Mod", "package-lock.json",
		"tasks/BUILD.bazel", "requirements-dev.txt", "nested/Dockerfile.test",
		"CMakePresets.json", "CMakeUserPresets.json", "next.config.js", "pytest.toml", "requirements.pip",
		"node_modules/dependency/index.js", "nested/Directory.Build.props", "binding.gyp", "native/includes/addon.gypi",
	} {
		m := sample()
		m.Files[0].Path = path
		requireFailure(t, encode(t, m), evalholdout.ErrConfigPath)
	}
	for _, path := range []string{"suite/é_test.go", "suite", "suite/é_test.go/nested"} {
		m := sample()
		m.Files[0].Path = path
		requireFailure(t, encode(t, m), evalholdout.ErrPathOverlap)
	}
	for _, assertion := range []string{"", "Class", ".method", "Class.", "Class.\nmethod", "Class.\u2067method"} {
		m := sample()
		m.Assertion = assertion
		requireFailure(t, encode(t, m), evalholdout.ErrAssertion)
	}
	for _, arg := range []string{"\x1b[31m", "\u009b31m", "line\rbreak", "line\u2029break", "bad\u200f"} {
		m := sample()
		m.BuildArgv[1] = arg
		requireFailure(t, encode(t, m), evalholdout.ErrArgv)
		m = sample()
		m.TestArgv[1] = arg
		requireFailure(t, encode(t, m), evalholdout.ErrArgv)
	}
	for _, digest := range []string{"latest", "image@" + sample().ImageDigest, "sha256:" + strings.Repeat("A", 64), "sha256:abcd"} {
		m := sample()
		m.ImageDigest = digest
		requireFailure(t, encode(t, m), evalholdout.ErrImageDigest)
	}
	m := sample()
	m.Version = 2
	requireFailure(t, encode(t, m), evalholdout.ErrVersion)
}

func TestParseRequiresOneReportPlaceholder(t *testing.T) {
	marker := evalholdout.ReportPathPlaceholder
	for _, argv := range [][]string{{"test"}, {marker, "test"}, {"test", marker, marker}, {"test", marker + marker}} {
		m := sample()
		m.TestArgv = argv
		requireFailure(t, encode(t, m), evalholdout.ErrArgv)
	}
	m := sample()
	m.TestArgv = []string{"test", "--report=" + marker}
	if _, err := evalholdout.Parse(strings.NewReader(encode(t, m))); err != nil {
		t.Fatal(err)
	}
}

func TestParseLimits(t *testing.T) {
	m := sample()
	m.Files = make([]evalholdout.Overlay, 64)
	for i := range m.Files {
		m.Files[i].Path = fmt.Sprintf("tests/test_%d.go", i)
	}
	m.Files[0].Path = strings.Repeat("é", 120)
	m.Files[0].Content = strings.Repeat("é", 128*1024)
	m.BuildArgv = slices.Repeat([]string{strings.Repeat("é", 256)}, 32)
	m.TestArgv = slices.Clone(m.BuildArgv)
	m.TestArgv[31] = strings.Repeat("x", 512-len(evalholdout.ReportPathPlaceholder)) + evalholdout.ReportPathPlaceholder
	raw := encode(t, m)
	padding := strings.Repeat(" ", evalholdout.MaxBundleBytes-len(raw))
	if _, err := evalholdout.Parse(strings.NewReader(raw + padding)); err != nil {
		t.Fatalf("exact limits rejected: %v", err)
	}
	requireFailure(t, raw+padding+" ", evalholdout.ErrTooLarge)
	requireFailure(t, encode(t, withExtraFile(m)), evalholdout.ErrFiles)

	m.Files[0].Path += "a"
	requireFailure(t, encode(t, m), evalholdout.ErrPath)
	m.Files[0].Path = "tests/long_test.go"
	m.Files[0].Content += "a"
	requireFailure(t, encode(t, m), evalholdout.ErrFiles)
	m.Files[0].Content = ""
	m.BuildArgv[0] += "a"
	requireFailure(t, encode(t, m), evalholdout.ErrArgv)
	m.BuildArgv[0] = "build"
	m.TestArgv = append(m.TestArgv, "extra")
	requireFailure(t, encode(t, m), evalholdout.ErrArgv)
	m.TestArgv = []string{}
	requireFailure(t, encode(t, m), evalholdout.ErrArgv)
	m.TestArgv = []string{"test"}
	m.BuildArgv = nil
	requireFailure(t, encode(t, m), evalholdout.ErrArgv)
}

func withExtraFile(m evalholdout.Manifest) evalholdout.Manifest {
	m.Files = append(m.Files, evalholdout.Overlay{Path: "tests/extra.go"})
	return m
}

type brokenReader struct{}

func (brokenReader) Read([]byte) (int, error) {
	return 0, errors.New("private reader diagnostic")
}

func TestParseReadFailures(t *testing.T) {
	if _, err := evalholdout.Parse(brokenReader{}); err != evalholdout.ErrRead {
		t.Fatalf("read error = %v", err)
	}
	reader := http.MaxBytesReader(nil, io.NopCloser(strings.NewReader(" ")), 0)
	if _, err := evalholdout.Parse(reader); err != evalholdout.ErrTooLarge {
		t.Fatalf("limited reader error = %v", err)
	}
}
