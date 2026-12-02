package evalartifact

import (
	"bytes"
	"context"
	"regexp"
	"strconv"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/storer"

	"github.com/vtmocanu/uzi/api/internal/gitpack"
)

type fileChange struct {
	before, after fileEntry
}

func checkPatch(ctx context.Context, patch []byte, changes map[string]fileChange, old, next storer.EncodedObjectStorer, pat string) error {
	if containsPAT(patch, pat) {
		return ErrPublicationCredential
	}
	cursor := patchCursor{rest: patch}
	remaining := int64(64 << 20)
	for len(cursor.rest) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		path, from, to, ok := patchPaths(cursor.pop())
		if !ok {
			return gitpack.Invalid("unsupported patch path")
		}
		change, ok := changes[path]
		if !ok {
			return gitpack.Invalid("unexpected or repeated patch path")
		}
		delete(changes, path)
		before, err := readPatchBlob(old, change.before, &remaining)
		if err != nil {
			return err
		}
		after, err := readPatchBlob(next, change.after, &remaining)
		if err != nil {
			return err
		}
		if containsPAT([]byte(path), pat) || containsPAT(before, pat) || containsPAT(after, pat) {
			return ErrPublicationCredential
		}
		// Git emits a file type change as an adjacent deletion and addition.
		// Permission-only changes still use old/new mode in one section.
		if !change.before.id.IsZero() && !change.after.id.IsZero() &&
			(change.before.mode == filemode.Symlink) != (change.after.mode == filemode.Symlink) {
			if err := cursor.file(ctx, from, to, fileChange{before: change.before}, before, nil); err != nil {
				return err
			}
			var secondPath string
			secondPath, from, to, ok = patchPaths(cursor.pop())
			if !ok || secondPath != path {
				return gitpack.Invalid("patch type change missing matching addition")
			}
			change.before = fileEntry{}
			before = nil
		}
		if err := cursor.file(ctx, from, to, change, before, after); err != nil {
			return err
		}
	}
	if len(changes) != 0 {
		return gitpack.Invalid("patch omits changed paths")
	}
	return nil
}

type patchCursor struct{ rest []byte }

func (p *patchCursor) pop() []byte {
	i := bytes.IndexByte(p.rest, '\n')
	if i < 0 {
		return nil
	}
	line := p.rest[:i+1]
	p.rest = p.rest[i+1:]
	return line
}

func (p *patchCursor) line(want string) bool { return string(p.pop()) == want }

// Git uses the same filename on both sides with fixed prefixes. With no
// quoting, the midpoint disambiguates spaces inside the filename.
func patchPaths(line []byte) (path, from, to string, ok bool) {
	header, ok := strings.CutPrefix(string(line), "diff --git ")
	if !ok || !strings.HasSuffix(header, "\n") {
		return "", "", "", false
	}
	header = strings.TrimSuffix(header, "\n")
	n := (len(header) - 1) / 2
	if n <= len("a/") || len(header) != 2*n+1 || header[n] != ' ' {
		return "", "", "", false
	}
	from, to = header[:n], header[n+1:]
	if strings.HasPrefix(from, `"a/`) && strings.HasPrefix(to, `"b/`) && from[3:] == to[3:] &&
		strings.HasSuffix(from, `"`) {
		path, ok = decodePatchPath(from[3 : len(from)-1])
		return path, from, to, ok
	}
	if !strings.HasPrefix(from, "a/") || !strings.HasPrefix(to, "b/") || from[2:] != to[2:] ||
		!literalPatchPath.MatchString(from[2:]) {
		return "", "", "", false
	}
	return from[2:], from, to, true
}

var literalPatchPath = regexp.MustCompile(`^[^\x00-\x1f\x7f"\\]+$`)

// Decode Git's C quoting byte for byte, including three-digit octal escapes.
func decodePatchPath(encoded string) (string, bool) {
	var decoded strings.Builder
	for i := 0; i < len(encoded); i++ {
		b := encoded[i]
		switch {
		case b == '\\':
			i++
			if i == len(encoded) {
				return "", false
			}
			const escapes = `abtnvfr"\`
			const values = "\a\b\t\n\v\f\r\"\\"
			if j := strings.IndexByte(escapes, encoded[i]); j >= 0 {
				b = values[j]
			} else {
				if i+2 >= len(encoded) || encoded[i] < '0' || encoded[i] > '3' ||
					encoded[i+1] < '0' || encoded[i+1] > '7' || encoded[i+2] < '0' || encoded[i+2] > '7' {
					return "", false
				}
				b = (encoded[i]-'0')<<6 | (encoded[i+1]-'0')<<3 | (encoded[i+2] - '0')
				if b == 0 {
					return "", false
				}
				i += 2
			}
		case b < ' ' || b == 0x7f || b == '"':
			return "", false
		}
		decoded.WriteByte(b)
	}
	return decoded.String(), decoded.Len() > 0
}

func (p *patchCursor) file(ctx context.Context, from, to string, change fileChange, before, after []byte) error {
	a, b := change.before, change.after
	modeChanged := a.mode != b.mode
	switch {
	case a.id.IsZero():
		from = "/dev/null"
		if !p.line("new file mode " + gitMode(b) + "\n") {
			return gitpack.Invalid("patch new mode")
		}
	case b.id.IsZero():
		to = "/dev/null"
		if !p.line("deleted file mode " + gitMode(a) + "\n") {
			return gitpack.Invalid("patch deleted mode")
		}
	case modeChanged:
		if !p.line("old mode "+gitMode(a)+"\n") || !p.line("new mode "+gitMode(b)+"\n") {
			return gitpack.Invalid("patch mode change")
		}
	}
	if a.id != b.id {
		if !patchIndex(p.pop(), a.id, b.id, modeChanged, gitMode(b)) {
			return gitpack.Invalid("unsupported patch index")
		}
	}
	if bytes.Equal(before, after) {
		return nil
	}
	// Git may terminate a file marker containing spaces with a tab,
	// including when the path is quoted.
	if bytes.IndexByte(before, 0) >= 0 || bytes.IndexByte(after, 0) >= 0 || !p.marker("--- ", from) || !p.marker("+++ ", to) {
		return gitpack.Invalid("unsupported patch body")
	}
	old, next := patchFile{rest: before}, patchFile{rest: after}
	for bytes.HasPrefix(p.rest, []byte("@@ ")) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := p.hunk(&old, &next); err != nil {
			return err
		}
	}
	if !bytes.Equal(old.rest, next.rest) {
		return gitpack.Invalid("patch does not reconstruct blob")
	}
	return nil
}

func (p *patchCursor) marker(prefix, path string) bool {
	line := strings.TrimSuffix(string(p.pop()), "\n")
	return line == prefix+path ||
		(strings.Contains(path, " ") && line == prefix+path+"\t")
}

func gitMode(entry fileEntry) string { return strconv.FormatUint(uint64(entry.mode), 8) }

func patchIndex(line []byte, a, b plumbing.Hash, modeChanged bool, mode string) bool {
	fields := strings.Split(strings.TrimSuffix(string(line), "\n"), " ")
	if len(fields) < 2 || fields[0] != "index" {
		return false
	}
	if modeChanged && len(fields) != 2 || !modeChanged && (len(fields) != 3 || fields[2] != mode) {
		return false
	}
	before, after, ok := strings.Cut(fields[1], "..")
	return ok && len(before) >= 4 && len(after) >= 4 &&
		strings.HasPrefix(a.String(), before) && strings.HasPrefix(b.String(), after)
}

var hunkHeader = regexp.MustCompile(`^@@ -([0-9]+)(?:,([0-9]+))? \+([0-9]+)(?:,([0-9]+))? @@[^\n]*\n$`)

type patchFile struct {
	rest []byte
	pos  int
}

func (f *patchFile) pop() []byte {
	if len(f.rest) == 0 {
		return nil
	}
	n := bytes.IndexByte(f.rest, '\n') + 1
	if n == 0 {
		n = len(f.rest)
	}
	line := f.rest[:n]
	f.rest = f.rest[n:]
	f.pos++
	return line
}

func hunkRange(start, count string) (pos, length int, ok bool) {
	pos, err := strconv.Atoi(start)
	if err != nil {
		return 0, 0, false
	}
	length = 1
	if count != "" {
		length, err = strconv.Atoi(count)
	}
	if length != 0 {
		pos--
	}
	return pos, length, err == nil && pos >= 0
}

func (p *patchCursor) hunk(old, next *patchFile) error {
	match := hunkHeader.FindStringSubmatch(string(p.pop()))
	if match == nil {
		return gitpack.Invalid("patch hunk header")
	}
	i, a, okA := hunkRange(match[1], match[2])
	j, b, okB := hunkRange(match[3], match[4])
	if !okA || !okB || i < old.pos || j < next.pos || i-old.pos != j-next.pos || a == 0 && b == 0 {
		return gitpack.Invalid("patch hunk range")
	}
	for old.pos < i {
		line := old.pop()
		if line == nil || !bytes.Equal(line, next.pop()) {
			return gitpack.Invalid("patch unchanged lines")
		}
	}
	for a != 0 || b != 0 {
		line := p.pop()
		if len(line) < 2 {
			return gitpack.Invalid("truncated patch hunk")
		}
		data := line[1:]
		const noNewline = "\\ No newline at end of file\n"
		if bytes.HasPrefix(p.rest, []byte(noNewline)) {
			p.rest = p.rest[len(noNewline):]
			data = data[:len(data)-1]
			if len(data) == 0 {
				return gitpack.Invalid("empty patch line without newline")
			}
		}
		op := line[0]
		if op != ' ' && op != '-' && op != '+' {
			return gitpack.Invalid("unsupported patch hunk line")
		}
		if op != '+' {
			if a == 0 || !bytes.Equal(old.pop(), data) {
				return gitpack.Invalid("patch base line")
			}
			a--
		}
		if op != '-' {
			if b == 0 || !bytes.Equal(next.pop(), data) {
				return gitpack.Invalid("patch candidate line")
			}
			b--
		}
	}
	return nil
}
