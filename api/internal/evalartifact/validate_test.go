package evalartifact

import (
	"bytes"
	"compress/zlib"
	"crypto/sha1" //nolint:gosec // Git pack and object fixture checksums.
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"
)

const (
	base = "1111111111111111111111111111111111111111"
	tree = "2222222222222222222222222222222222222222"
	// Verified independently using git hash-object -t commit --stdin.
	neutral    = "75133773a446d3b193528146cfbf5b438a5e43a0"
	commitText = "tree " + tree + "\nparent " + base + "\n" +
		"author Uzi Eval <eval@uzi.invalid> 0 +0000\n" +
		"committer Uzi Eval <eval@uzi.invalid> 0 +0000\n\nEval artifact\n"
)

func packedObject(t *testing.T, kind byte, size int, baseRef, body []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	first := kind<<4 | byte(size&15)
	size >>= 4
	for size > 0 {
		out.WriteByte(first | 128)
		first = byte(size & 127)
		size >>= 7
	}
	out.WriteByte(first)
	out.Write(baseRef)
	zw := zlib.NewWriter(&out)
	if _, err := zw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func packet(version, count uint32, objs ...[]byte) []byte {
	p := binary.BigEndian.AppendUint32([]byte("PACK"), version)
	p = binary.BigEndian.AppendUint32(p, count)
	for _, obj := range objs {
		p = append(p, obj...)
	}
	sum := sha1.Sum(p) //nolint:gosec // Git pack fixture trailer.
	return append(p, sum[:]...)
}

func TestValidateThinPack(t *testing.T) {
	c := packedObject(t, 1, len(commitText), nil, []byte(commitText))
	external := bytes.Repeat([]byte{0x33}, sha1.Size)
	// Base length 1, target length 2, literal insertion of two bytes.
	instructions := []byte{1, 2, 2, 'a', 'b'}
	ref := packedObject(t, 7, len(instructions), external, instructions)
	ofsInstructions := []byte{2, 2, 2, 'c', 'd'}
	ofs := packedObject(t, 6, len(ofsInstructions), testDistance(t, len(ref)), ofsInstructions)
	for _, version := range []uint32{2, 3} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			p := packet(version, 3, c, ref, ofs)
			if err := Validate(t.Context(), make([]byte, MaxPatchBytes), p, base, tree, neutral); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestValidateIndependentPayloadCaps(t *testing.T) {
	c := packedObject(t, 1, len(commitText), nil, []byte(commitText))
	for _, tc := range []struct {
		name        string
		patch, pack []byte
	}{
		{"oversized patch with small pack", make([]byte, MaxPatchBytes+1), packet(2, 1, c)},
		{"oversized pack with empty patch", nil, make([]byte, MaxPackBytes+1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := Validate(t.Context(), tc.patch, tc.pack, base, tree, neutral); !errors.Is(err, ErrTooLarge) {
				t.Fatalf("got %v, want ErrTooLarge", err)
			}
		})
	}
}

// testDistance encodes the one- and two-byte offsets used by these fixtures.
func testDistance(t *testing.T, distance int) []byte {
	t.Helper()
	if distance < 1 || distance >= 1<<14 {
		t.Fatalf("fixture distance out of range: %d", distance)
	}
	low := byte(distance & 127)
	if distance < 128 {
		return []byte{low}
	}
	return []byte{128 | byte(((distance>>7)-1)&127), low}
}

func TestValidateMalformedPack(t *testing.T) {
	c := packedObject(t, 1, len(commitText), nil, []byte(commitText))
	badHash := packet(2, 1, c)
	badHash[len(badHash)-1] ^= 1
	badZlib := packedObject(t, 3, 3, nil, []byte("abc"))
	badZlib[len(badZlib)-1] ^= 1
	commitID, err := hex.DecodeString(neutral)
	if err != nil {
		t.Fatal(err)
	}
	distance := testDistance(t, len(c))
	delta := []byte{1, 1, 1, 'a'}
	for _, tc := range []struct {
		name string
		pack []byte
	}{
		{"empty pack", nil},
		{"unsupported version", packet(4, 1, c)},
		{"checksum mismatch", badHash},
		{"trailing bytes", append(packet(2, 1, c), 0)},
		{"extra bytes before valid checksum", packet(2, 1, c, []byte{0})},
		{"object count too high for contents", packet(2, 2, c)},
		{"missing commit", packet(2, 0)},
		{"multiple commits", packet(2, 2, c, c)},
		{"unknown type", packet(2, 2, c, []byte{0x50})},
		{"object length overflow", packet(2, 2, c, bytes.Repeat([]byte{0xff}, 12))},
		{"truncated REF base", packet(2, 2, c, []byte{0x70, 1, 2})},
		{"OFS base inside object", packet(2, 2, c, []byte{0x60, 1})},
		{"OFS commit delta", packet(2, 2, c, packedObject(t, 6, len(delta), distance, delta))},
		{"REF commit delta before commit", packet(2, 2, packedObject(t, 7, len(delta), commitID, delta), c)},
		{"short inflated object", packet(2, 2, c, packedObject(t, 3, 4, nil, []byte("abc")))},
		{"corrupt zlib checksum", packet(2, 2, c, badZlib)},
		{"truncated zlib trailer", packet(2, 2, c, badZlib[:len(badZlib)-1])},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := Validate(t.Context(), nil, tc.pack, base, tree, neutral); !errors.Is(err, ErrInvalid) {
				t.Fatalf("got %v, want ErrInvalid", err)
			}
		})
	}
}

func TestValidatePackAmplification(t *testing.T) {
	c := packedObject(t, 1, len(commitText), nil, []byte(commitText))
	body := make([]byte, 24<<20)
	blob := packedObject(t, 3, len(body), nil, body)
	for _, tc := range []struct {
		name string
		pack []byte
		want error
	}{
		{"count", packet(2, maxObjects+1, c), ErrTooLarge},
		{"per object", packet(2, 2, c, packedObject(t, 3, maxObjectBytes+1, nil, nil)), ErrTooLarge},
		{"cumulative", packet(2, 7, c, blob, blob, blob, blob, blob, blob), ErrTooLarge},
		{"lying length", packet(2, 2, c, packedObject(t, 3, 1, nil, body)), ErrInvalid},
		{"lying delta length", packet(2, 2, c, packedObject(t, 7, 0, bytes.Repeat([]byte{3}, sha1.Size), body)), ErrInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := Validate(t.Context(), nil, tc.pack, base, tree, neutral); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
}

func TestValidateNeutralCommit(t *testing.T) {
	for _, tc := range []struct {
		name, text, id string
	}{
		{"wrong parent", strings.Replace(commitText, base, tree, 1), ""},
		{"wrong tree", strings.Replace(commitText, tree, base, 1), ""},
		{"two parents", strings.Replace(commitText, "author ", "parent "+tree+"\nauthor ", 1), ""},
		{"author", strings.Replace(commitText, "Uzi Eval", "A Worker", 1), ""},
		{"committer", strings.Replace(commitText, "committer Uzi Eval", "committer A Worker", 1), ""},
		{"date", strings.Replace(commitText, "0 +0000", "1 +0000", 1), ""},
		{"message", strings.Replace(commitText, "Eval artifact", "User artifact", 1), ""},
		{"trailer", commitText + "\nSigned-off-by: A Worker <worker@invalid>\n", ""},
		{"extra header", strings.Replace(commitText, "\n\n", "\nencoding UTF-8\n\n", 1), ""},
		{"wrong hash", commitText, base},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := tc.id
			if id == "" {
				sum := sha1.Sum([]byte(fmt.Sprintf("commit %d\x00%s", len(tc.text), tc.text))) //nolint:gosec // Git commit fixture ID.
				id = hex.EncodeToString(sum[:])
			}
			c := packedObject(t, 1, len(tc.text), nil, []byte(tc.text))
			if err := Validate(t.Context(), nil, packet(2, 1, c), base, tree, id); !errors.Is(err, ErrInvalid) {
				t.Fatalf("got %v, want ErrInvalid", err)
			}
		})
	}
}
