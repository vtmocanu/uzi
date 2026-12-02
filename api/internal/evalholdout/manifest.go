// Package evalholdout validates synthetic eval holdout manifests.
package evalholdout

import (
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// MaxBundleBytes limits both the encoded JSON and the decoded payload.
const MaxBundleBytes = 2 * 1024 * 1024

// ReportPathPlaceholder designates where the launcher passes a fresh JUnit path.
const ReportPathPlaceholder = "{UZI_JUNIT_PATH}"

const (
	maxFiles     = 64
	maxFileBytes = 256 * 1024
	maxPathBytes = 240
	maxArgs      = 32
	maxArgBytes  = 512
)

// Failure is a stable validation error code. Parse returns only these codes.
type Failure string

const (
	ErrTooLarge    Failure = "holdout_too_large"
	ErrRead        Failure = "holdout_read_failed"
	ErrJSON        Failure = "holdout_invalid_json"
	ErrVersion     Failure = "holdout_unsupported_version"
	ErrImageDigest Failure = "holdout_invalid_image_digest"
	ErrAssertion   Failure = "holdout_invalid_assertion"
	ErrArgv        Failure = "holdout_invalid_argv"
	ErrFiles       Failure = "holdout_invalid_files"
	ErrPath        Failure = "holdout_invalid_path"
	ErrPathOverlap Failure = "holdout_overlapping_paths"
	ErrConfigPath  Failure = "holdout_configuration_path"
)

func (f Failure) Error() string { return string(f) }

// Manifest is the validated v1 bundle. Files are sorted by path, argv retains
// its submitted order, and strings preserve their decoded bytes. Treat the
// returned slices as read-only.
type Manifest struct {
	Version     int       `json:"version"`
	Files       []Overlay `json:"files"`
	BuildArgv   []string  `json:"build_argv"`
	TestArgv    []string  `json:"test_argv"`
	ImageDigest string    `json:"image_digest"`
	Assertion   string    `json:"assertion"`
}

// Overlay represents an inline regular file containing UTF-8 text.
type Overlay struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

type manifestInput struct {
	Version     int            `json:"version"`
	Files       []overlayInput `json:"files"`
	BuildArgv   []*string      `json:"build_argv"`
	TestArgv    []*string      `json:"test_argv"`
	ImageDigest string         `json:"image_digest"`
	Assertion   string         `json:"assertion"`
}

type overlayInput struct {
	Path    string  `json:"path"`
	Content *string `json:"content"`
}

var imageDigestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// Parse reads one v1 JSON manifest. The decoded budget counts the bytes in
// paths, contents, argv entries, the digest and the assertion. Read and
// decoder errors are replaced with fixed codes.
func Parse(r io.Reader) (Manifest, error) {
	data, err := io.ReadAll(io.LimitReader(r, MaxBundleBytes+1))
	var limitErr *http.MaxBytesError
	if len(data) > MaxBundleBytes || errors.As(err, &limitErr) {
		return Manifest{}, ErrTooLarge
	}
	if err != nil {
		return Manifest{}, ErrRead
	}
	var input manifestInput
	if err := decodeManifest(data, &input); err != nil {
		return Manifest{}, ErrJSON
	}
	return input.validate()
}

func (m manifestInput) validate() (Manifest, error) {
	if m.Version != 1 {
		return Manifest{}, ErrVersion
	}
	if !imageDigestPattern.MatchString(m.ImageDigest) {
		return Manifest{}, ErrImageDigest
	}
	assertion := strings.TrimSpace(m.Assertion)
	if len(assertion) < 3 || !strings.Contains(assertion[1:len(assertion)-1], ".") || !safeIdentifier(m.Assertion) {
		return Manifest{}, ErrAssertion
	}
	buildArgv, buildBytes, err := validateArgv(m.BuildArgv)
	if err != nil {
		return Manifest{}, err
	}
	testArgv, testBytes, err := validateArgv(m.TestArgv)
	if err != nil {
		return Manifest{}, err
	}
	if !hasReportPathPlaceholder(testArgv) {
		return Manifest{}, ErrArgv
	}
	files, fileBytes, err := validateFiles(m.Files)
	if err != nil {
		return Manifest{}, err
	}
	if len(m.ImageDigest)+len(m.Assertion)+buildBytes+testBytes+fileBytes > MaxBundleBytes {
		return Manifest{}, ErrTooLarge
	}
	return Manifest{
		Version: m.Version, Files: files, BuildArgv: buildArgv, TestArgv: testArgv,
		ImageDigest: m.ImageDigest, Assertion: m.Assertion,
	}, nil
}

func hasReportPathPlaceholder(argv []string) bool {
	if strings.Contains(argv[0], ReportPathPlaceholder) {
		return false
	}
	count := 0
	for _, arg := range argv[1:] {
		count += strings.Count(arg, ReportPathPlaceholder)
	}
	return count == 1
}

func validateArgv(input []*string) ([]string, int, error) {
	if len(input) == 0 || len(input) > maxArgs || input[0] == nil || strings.TrimSpace(*input[0]) == "" {
		return nil, 0, ErrArgv
	}
	argv := make([]string, len(input))
	var size int
	for i, arg := range input {
		if arg == nil || len(*arg) > maxArgBytes || !safeIdentifier(*arg) {
			return nil, 0, ErrArgv
		}
		argv[i] = *arg
		size += len(*arg)
	}
	return argv, size, nil
}

func validateFiles(input []overlayInput) ([]Overlay, int, error) {
	if input == nil || len(input) > maxFiles {
		return nil, 0, ErrFiles
	}
	files := make([]Overlay, 0, len(input))
	paths := make(map[string]struct{}, len(input))
	var size int
	for _, file := range input {
		if file.Content == nil || len(*file.Content) > maxFileBytes {
			return nil, 0, ErrFiles
		}
		if err := validatePath(file.Path); err != nil {
			return nil, 0, err
		}
		if _, exists := paths[file.Path]; exists {
			return nil, 0, ErrPathOverlap
		}
		paths[file.Path] = struct{}{}
		files = append(files, Overlay{Path: file.Path, Content: *file.Content})
		size += len(file.Path) + len(*file.Content)
	}
	for _, file := range files {
		for offset, r := range file.Path {
			if r == '/' {
				if _, exists := paths[file.Path[:offset]]; exists {
					return nil, 0, ErrPathOverlap
				}
			}
		}
	}
	slices.SortFunc(files, func(a, b Overlay) int { return strings.Compare(a.Path, b.Path) })
	return files, size, nil
}

func safeIdentifier(value string) bool {
	for _, r := range value {
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp) {
			return false
		}
	}
	return true
}
