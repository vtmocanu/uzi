package gitpack

import (
	"bufio"
	"bytes"
	"errors"
	"strings"
	"testing"
)

// invalidText is the exact error a caller sees for a violated check.
func invalidText(check string) string {
	return ErrInvalid.Error() + ": " + check
}

// checkInvalid reports whether err is ErrInvalid for exactly the named check.
func checkInvalid(t *testing.T, err error, check string) {
	t.Helper()
	if !errors.Is(err, ErrInvalid) || err.Error() != invalidText(check) {
		t.Errorf("err = %v, want %q", err, invalidText(check))
	}
}

// A copy operand's offset is bounded by the delta's declared base size. Without
// that bound, baseSize-offset underflows and an out-of-range copy is accepted.
func TestValidateDeltaCopyOffsetWithinBase(t *testing.T) {
	// Base 2, target 1, then one copy op (0x91: one offset byte, one length byte).
	inBase := []byte{2, 1, 0x91, 1, 1}
	pastBase := []byte{2, 1, 0x91, 3, 1}

	size, err := ValidateDelta(bufio.NewReader(bytes.NewReader(inBase)), REFDelta, 0)
	if size != 1 || err != nil {
		t.Errorf("copy at offset 1 of base 2: got (%d, %v), want (1, nil)", size, err)
	}

	size, err = ValidateDelta(bufio.NewReader(bytes.NewReader(pastBase)), REFDelta, 0)
	if size != 0 {
		t.Errorf("copy at offset 3 of base 2: size = %d, want 0", size)
	}
	checkInvalid(t, err, "delta copy operands or range")
}

func TestObjectHeader(t *testing.T) {
	maxBody := append([]byte{0xBF}, bytes.Repeat([]byte{0xFF}, 8)...)
	tests := []struct {
		name     string
		in       []byte
		wantKind byte
		wantSize uint64
	}{
		{"blob size 0", []byte{0x30}, BlobObject, 0},
		{"blob size 1", []byte{0x31}, BlobObject, 1},
		{"blob size 15", []byte{0x3F}, BlobObject, 15},
		{"OFS delta size 15", []byte{0x6F}, OFSDelta, 15},
		{"tree size 15", []byte{0x2F}, TreeObject, 15},
		{"blob size 16 over two bytes", []byte{0xB0, 0x01}, BlobObject, 16},
		{"largest representable size", append(bytes.Clone(maxBody), 0x0F), BlobObject, ^uint64(0)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kind, size, err := ObjectHeader(bytes.NewReader(tt.in))
			// For the single- and two-byte rows this is a precondition for the
			// decoded fields; only the largest-size row's error is coverage (the
			// bits bound tightened to >= rejects it).
			if err != nil {
				t.Errorf("err = %v, want nil", err)
			}
			if kind != tt.wantKind {
				t.Errorf("kind = %d, want %d", kind, tt.wantKind)
			}
			if size != tt.wantSize {
				t.Errorf("size = %d, want %d", size, tt.wantSize)
			}
		})
	}
}

func TestObjectHeaderRejectsOverflow(t *testing.T) {
	// A zero continuation byte at shift 67 contributes no bits, so only the shift
	// bound rejects it; Go defines x<<67 as 0 for uint64.
	shiftPast64 := append(append([]byte{0xB0}, bytes.Repeat([]byte{0x80}, 9)...), 0x00)
	// At shift 60 only four bits fit; 0x1F needs a fifth. Without the bound its
	// low four bits would decode to the same ^uint64(0) as the 0x0F row.
	bitsPast64 := append(append([]byte{0xBF}, bytes.Repeat([]byte{0xFF}, 8)...), 0x1F)

	for name, in := range map[string][]byte{"shift past 64": shiftPast64, "bits past 64": bitsPast64} {
		t.Run(name, func(t *testing.T) {
			kind, size, err := ObjectHeader(bytes.NewReader(in))
			if kind != 0 || size != 0 {
				t.Errorf("got (%d, %d), want (0, 0)", kind, size)
			}
			checkInvalid(t, err, "object length encoding")
		})
	}
}

func TestOffsetDistance(t *testing.T) {
	t.Run("two-byte distance equal to the offset", func(t *testing.T) {
		got, err := OffsetDistance(bytes.NewReader([]byte{0x80, 0x00}), 128)
		if got != 128 || err != nil {
			t.Errorf("got (%d, %v), want (128, nil)", got, err)
		}
	})
	t.Run("one-byte distance below the offset", func(t *testing.T) {
		got, err := OffsetDistance(bytes.NewReader([]byte{0x05, 0xAA}), 10)
		if got != 5 || err != nil {
			t.Errorf("got (%d, %v), want (5, nil)", got, err)
		}
	})
	t.Run("zero distance", func(t *testing.T) {
		_, err := OffsetDistance(bytes.NewReader([]byte{0x00}), 10)
		checkInvalid(t, err, "OFS delta offset")
	})
	t.Run("stops reading once the distance passes the offset", func(t *testing.T) {
		r := bytes.NewReader([]byte{0xFF, 0xFF, 0xFF, 0x00, 0xAA})
		if _, err := OffsetDistance(r, 10); err == nil {
			t.Fatal("precondition: want an error for a distance past the offset")
		}
		if r.Len() != 4 {
			t.Errorf("unread bytes = %d, want 4 (only the first byte consumed)", r.Len())
		}
	})
}

func TestConsumeObject(t *testing.T) {
	tests := []struct {
		name    string
		src     string
		size    int64
		wantDst string
		wantErr string // empty means nil
	}{
		{"exact size", "abc", 3, "abc", ""},
		{"exact size four", "abcd", 4, "abcd", ""},
		{"one byte past the size", "abcd", 3, "abc", "long or corrupt object"},
		{"short of the size", "ab", 3, "", "short or corrupt object"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var dst bytes.Buffer
			err := ConsumeObject(&dst, strings.NewReader(tt.src), tt.size)
			if tt.wantDst != "" && dst.String() != tt.wantDst {
				t.Errorf("dst = %q, want %q", dst.String(), tt.wantDst)
			}
			if tt.wantErr == "" {
				if err != nil {
					t.Errorf("err = %v, want nil", err)
				}
				return
			}
			checkInvalid(t, err, tt.wantErr)
		})
	}
}

type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }

// A read that fails after the declared contents is not a clean end of object.
func TestVerifyObjectEndRejectsReadError(t *testing.T) {
	err := VerifyObjectEnd(failingReader{err: errors.New("inflate failed")})
	checkInvalid(t, err, "long or corrupt object")
}
