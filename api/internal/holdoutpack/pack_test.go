package holdoutpack

import (
	"bytes"
	"context"
	"crypto/sha1" //nolint:gosec // Git SHA-1 object IDs are the wire format.
	"encoding/binary"
	"errors"
	"io"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/gitpack"
	"github.com/vtmocanu/uzi/api/internal/gitpack/gitpacktest"
)

func TestPreflightHoldoutPack(t *testing.T) {
	base := gitpacktest.PackedObject(t, gitpack.BlobObject, 2, nil, []byte("ab"))
	baseID := sha1.Sum([]byte("blob 2\x00ab")) //nolint:gosec // Git SHA-1 object ID.
	refProgram := []byte{2, 3, 0x90, 2, 1, 'c'}
	ref := gitpacktest.PackedObject(t, gitpack.REFDelta, len(refProgram), baseID[:], refProgram)
	ofsProgram := []byte{3, 3, 0x90, 3}
	ofs := gitpacktest.PackedObject(t, gitpack.OFSDelta, len(ofsProgram), gitpacktest.Distance(t, len(ref)), ofsProgram)
	for _, version := range []uint32{2, 3} {
		pack := gitpacktest.Packet(version, 3, base, ref, ofs)
		limits := Limits{PackBytes: len(pack), Entries: 3, ObjectBytes: 6, InflatedBytes: 18}
		got, err := Preflight(t.Context(), bytes.NewReader(pack), limits)
		if err != nil || !bytes.Equal(got, pack) {
			t.Fatalf("version %d: got %d bytes and %v, want original %d bytes", version, len(got), err, len(pack))
		}
	}
}

func TestPreflightHoldoutPackBudgets(t *testing.T) {
	bigBody := bytes.Repeat([]byte("a"), 4096)
	bigBlob := gitpacktest.PackedObject(t, gitpack.BlobObject, len(bigBody), nil, bigBody)
	// This small REF delta produces 4096 bytes by copying a 256-byte base sixteen times.
	deltaBody := binary.AppendUvarint(nil, 256)
	deltaBody = binary.AppendUvarint(deltaBody, 4096)
	deltaBody = append(deltaBody, bytes.Repeat([]byte{0xa0, 1}, 16)...)
	refID := bytes.Repeat([]byte{1}, 20)
	delta := gitpacktest.PackedObject(t, gitpack.REFDelta, len(deltaBody), refID, deltaBody)
	baseTooLarge := gitpacktest.PackedObject(t, gitpack.REFDelta, 5, refID, []byte{0x80, 0x20, 1, 1, 'x'})
	smallBlob := gitpacktest.PackedObject(t, gitpack.BlobObject, 256, nil, bigBody[:256])
	tests := []struct {
		name   string
		pack   []byte
		limits Limits
	}{
		{"compressed", gitpacktest.Packet(2, 1, bigBlob), Limits{16, 4, 8192, 8192}},
		{"full object", gitpacktest.Packet(2, 1, bigBlob), Limits{1024, 4, 512, 8192}},
		{"delta program", gitpacktest.Packet(2, 1, delta), Limits{1024, 4, 16, 8192}},
		{"delta result", gitpacktest.Packet(2, 1, delta), Limits{1024, 4, 512, 8192}},
		{"delta declared base", gitpacktest.Packet(2, 1, baseTooLarge), Limits{1024, 4, 512, 8192}},
		{"entries", gitpacktest.Packet(2, 2, smallBlob, smallBlob), Limits{1024, 1, 512, 8192}},
		{"aggregate entries", gitpacktest.Packet(2, 2, smallBlob, smallBlob), Limits{1024, 4, 512, 511}},
		{"aggregate delta result", gitpacktest.Packet(2, 2, smallBlob, delta), Limits{1024, 4, 4096, 256 + uint64(len(deltaBody)) + 4095}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := bytes.NewReader(tc.pack)
			got, err := Preflight(t.Context(), r, tc.limits)
			if got != nil || !errors.Is(err, gitpack.ErrTooLarge) {
				t.Fatalf("got %d bytes and %v, want nil and gitpack.ErrTooLarge", len(got), err)
			}
			if read := len(tc.pack) - r.Len(); read != min(len(tc.pack), tc.limits.PackBytes+1) {
				t.Fatalf("read %d bytes with pack cap %d", read, tc.limits.PackBytes)
			}
		})
	}
}

func TestPreflightHoldoutPackFraming(t *testing.T) {
	blob := gitpacktest.PackedObject(t, gitpack.BlobObject, 2, nil, []byte("ab"))
	badZlib := bytes.Clone(blob)
	badZlib[len(badZlib)-1] ^= 1
	// Set FDICT with the Adler-32 of an empty dictionary, which Go's zlib
	// reader would otherwise accept with its default nil dictionary.
	withDictionary := append([]byte{blob[0], 0x78, 0x20, 0, 0, 0, 1}, blob[3:]...)
	pack := gitpacktest.Packet(2, 1, blob)
	badChecksum := bytes.Clone(pack)
	badChecksum[len(badChecksum)-1] ^= 1
	program := []byte{2, 1, 1, 'x'}
	malformed := []byte{2, 2, 1, 'x'}
	for _, tc := range []struct {
		name string
		pack []byte
	}{
		{"missing trailer byte", pack[:len(pack)-1]},
		{"trailing transport byte", append(bytes.Clone(pack), 0)},
		{"bad checksum", badChecksum},
		{"checksum covers extra entry", gitpacktest.Packet(2, 1, blob, blob)},
		{"too few entries", gitpacktest.Packet(2, 2, blob)},
		{"invalid version", gitpacktest.Packet(4, 1, blob)},
		{"bad zlib checksum", gitpacktest.Packet(2, 1, badZlib)},
		{"preset zlib dictionary", gitpacktest.Packet(2, 1, withDictionary)},
		{"full output exceeds header", gitpacktest.Packet(2, 1, gitpacktest.PackedObject(t, gitpack.BlobObject, 1, nil, []byte("ab")))},
		{"invalid OFS target", gitpacktest.Packet(2, 2, blob, gitpacktest.PackedObject(t, gitpack.OFSDelta, len(program), []byte{1}, program))},
		{"incorrect delta result length", gitpacktest.Packet(2, 2, blob, gitpacktest.PackedObject(t, gitpack.OFSDelta, len(malformed), gitpacktest.Distance(t, len(blob)), malformed))},
		{"short delta program", gitpacktest.Packet(2, 2, blob, gitpacktest.PackedObject(t, gitpack.OFSDelta, len(program)+1, gitpacktest.Distance(t, len(blob)), program))},
		{"long delta program", gitpacktest.Packet(2, 2, blob, gitpacktest.PackedObject(t, gitpack.OFSDelta, len(program), gitpacktest.Distance(t, len(blob)), append(bytes.Clone(program), 0)))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Preflight(t.Context(), bytes.NewReader(tc.pack), Limits{1024, 4, 64, 128})
			if got != nil || !errors.Is(err, gitpack.ErrInvalid) {
				t.Fatalf("got %d bytes and %v, want nil and gitpack.ErrInvalid", len(got), err)
			}
		})
	}
}

type holdoutTestReader func([]byte) (int, error)

func (r holdoutTestReader) Read(p []byte) (int, error) { return r(p) }

func TestPreflightHoldoutPackReadErrors(t *testing.T) {
	pack := gitpacktest.Packet(2, 0)
	limits := Limits{len(pack), 1, 1, 1}
	t.Run("pre-canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		r := holdoutTestReader(func([]byte) (int, error) {
			t.Fatal("read called after context cancellation")
			return 0, io.EOF
		})
		got, err := Preflight(ctx, r, limits)
		if got != nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("got %d bytes and %v, want nil and context.Canceled", len(got), err)
		}
	})
	t.Run("canceled at transport EOF", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		r := holdoutTestReader(func(p []byte) (int, error) {
			cancel()
			return copy(p, pack), io.EOF
		})
		got, err := Preflight(ctx, r, limits)
		if got != nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("got %d bytes and %v, want nil and context.Canceled", len(got), err)
		}
	})
	t.Run("transport error after complete trailer", func(t *testing.T) {
		transportErr := errors.New("transport interrupted")
		r := io.MultiReader(bytes.NewReader(pack), holdoutTestReader(func([]byte) (int, error) {
			return 0, transportErr
		}))
		got, err := Preflight(t.Context(), r, limits)
		if got != nil || !errors.Is(err, transportErr) {
			t.Fatalf("got %d bytes and %v, want nil and transport error", len(got), err)
		}
	})
	t.Run("no progress", func(t *testing.T) {
		r := holdoutTestReader(func([]byte) (int, error) { return 0, nil })
		got, err := Preflight(t.Context(), r, limits)
		if got != nil || !errors.Is(err, io.ErrNoProgress) {
			t.Fatalf("got %d bytes and %v, want nil and io.ErrNoProgress", len(got), err)
		}
	})
}
