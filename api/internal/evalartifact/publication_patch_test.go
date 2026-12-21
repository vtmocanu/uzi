package evalartifact

import (
	"errors"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
)

// The patch parser checks a worker-supplied diff byte for byte. These cases
// pin each refusal to one check and each accepted value to its exact bytes,
// which the end-to-end git tests in pushbroker do not isolate.

func TestDecodePatchPath(t *testing.T) {
	for _, tc := range []struct {
		name, encoded, want string
		ok                  bool
	}{
		{"named tab escape", `a\tb`, "a\tb", true},
		{"named newline escape", `a\nb`, "a\nb", true},
		{"escaped quote", `q\"x`, `q"x`, true},
		{"escaped backslash", `\\`, `\`, true},
		{"octal low byte", `\001`, "\x01", true},
		{"octal first and third digits", `\301`, "\xc1", true},
		{"octal first and second digits", `\310`, "\xc8", true},
		{"octal max byte", `\377`, "\xff", true},
		{"octal UTF-8 sequence", `caf\303\251`, "café", true},

		{"first octal digit above 3", `\401`, "", false},
		{"second octal digit not octal", `\381`, "", false},
		{"third octal digit not octal", `\318`, "", false},
		{"octal NUL", `\000`, "", false},
		{"truncated octal escape", `\30`, "", false},
		{"trailing backslash", `abc\`, "", false},
		{"raw quote", `a"b`, "", false},
		{"raw control byte", "a\x01b", "", false},
		{"empty", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := decodePatchPath(tc.encoded)
			if got != tc.want || ok != tc.ok {
				t.Fatalf("decodePatchPath(%q) = (%q, %v), want (%q, %v)", tc.encoded, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestPatchPaths(t *testing.T) {
	for _, tc := range []struct {
		name, line, path, from, to string
		ok                         bool
	}{
		{"unquoted path with space", "diff --git a/x y b/x y\n", "x y", "a/x y", "b/x y", true},
		{"quoted path keeps quoted markers", "diff --git \"a/caf\\303\\251\" \"b/caf\\303\\251\"\n",
			"café", `"a/caf\303\251"`, `"b/caf\303\251"`, true},

		{"different paths", "diff --git a/x b/y\n", "", "", "", false},
		{"missing newline", "diff --git a/x b/x", "", "", "", false},
		{"unquoted quote character", "diff --git a/x\"y b/x\"y\n", "", "", "", false},
		{"unquoted backslash", "diff --git a/x\\y b/x\\y\n", "", "", "", false},
		{"wrong source prefix", "diff --git c/x b/x\n", "", "", "", false},
		{"wrong destination prefix", "diff --git a/x c/x\n", "", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, from, to, ok := patchPaths([]byte(tc.line))
			if path != tc.path || from != tc.from || to != tc.to || ok != tc.ok {
				t.Fatalf("patchPaths(%q) = (%q, %q, %q, %v), want (%q, %q, %q, %v)",
					tc.line, path, from, to, ok, tc.path, tc.from, tc.to, tc.ok)
			}
		})
	}
}

func TestHunkRange(t *testing.T) {
	for _, tc := range []struct {
		start, count string
		pos, length  int
		ok           bool
	}{
		{"3", "", 2, 1, true},
		{"2", "0", 2, 0, true},
		{"3", "0", 3, 0, true},
		{"0", "0", 0, 0, true}, // git's new-file -0,0 form
		{"0", "1", -1, 1, false},
		{"99999999999999999999", "1", 0, 0, false}, // start overflows Atoi
	} {
		t.Run(tc.start+","+tc.count, func(t *testing.T) {
			pos, length, ok := hunkRange(tc.start, tc.count)
			if ok != tc.ok || ok && (pos != tc.pos || length != tc.length) {
				t.Fatalf("hunkRange(%q, %q) = (%d, %d, %v), want (%d, %d, %v)",
					tc.start, tc.count, pos, length, ok, tc.pos, tc.length, tc.ok)
			}
		})
	}
}

func TestPatchIndex(t *testing.T) {
	a := plumbing.NewHash(strings.Repeat("1", 40))
	b := plumbing.NewHash(strings.Repeat("2", 40))
	for _, tc := range []struct {
		name, line  string
		modeChanged bool
		want        bool
	}{
		{"same mode with mode field", "index 1111..2222 100644\n", false, true},
		{"same mode without mode field", "index 1111..2222\n", false, false},
		{"mode change without mode field", "index 1111..2222\n", true, true},
		{"mode change with mode field", "index 1111..2222 100644\n", true, false},
		{"same mode with other mode", "index 1111..2222 100755\n", false, false},
		{"abbreviation shorter than four", "index 111..2222 100644\n", false, false},
		{"base prefix mismatch", "index 3333..2222 100644\n", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := patchIndex([]byte(tc.line), a, b, tc.modeChanged, "100644"); got != tc.want {
				t.Fatalf("patchIndex(%q, modeChanged=%v) = %v, want %v", tc.line, tc.modeChanged, got, tc.want)
			}
		})
	}
}

func TestPatchFileNoNewlineAtEOF(t *testing.T) {
	const patch = "index 1111..2222 100644\n" +
		"--- a/f\n" +
		"+++ b/f\n" +
		"@@ -1,2 +1,2 @@\n" +
		" a\n" +
		"-b\n" +
		"\\ No newline at end of file\n" +
		"+c\n" +
		"\\ No newline at end of file\n"
	change := fileChange{
		before: fileEntry{id: plumbing.NewHash(strings.Repeat("1", 40)), mode: filemode.Regular},
		after:  fileEntry{id: plumbing.NewHash(strings.Repeat("2", 40)), mode: filemode.Regular},
	}
	check := func(after string) error {
		cursor := patchCursor{rest: []byte(patch)}
		return cursor.file(t.Context(), "a/f", "b/f", change, []byte("a\nb"), []byte(after))
	}

	t.Run("candidate without final newline", func(t *testing.T) {
		if err := check("a\nc"); err != nil {
			t.Fatalf("file() = %v, want the patch accepted", err)
		}
	})
	t.Run("candidate with final newline", func(t *testing.T) {
		if err := check("a\nc\n"); !errors.Is(err, ErrInvalid) {
			t.Fatalf("file() = %v, want ErrInvalid", err)
		}
	})
}
