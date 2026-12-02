// Package gitpack contains the shared framing primitives for bounded Git pack validation.
package gitpack

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Git pack and delta framing constants.
const (
	HeaderSize    = 12
	MinDeltaBytes = 4 // Git's patch_delta minimum.

	CommitObject = 1
	TreeObject   = 2
	BlobObject   = 3
	TagObject    = 4
	OFSDelta     = 6
	REFDelta     = 7
)

var (
	// ErrTooLarge indicates a payload or pack budget violation.
	ErrTooLarge = errors.New("eval artifact exceeds size limits")
	// ErrInvalid indicates invalid pack framing or a noncanonical commit.
	ErrInvalid = errors.New("invalid eval artifact")
)

// Invalid describes a violated Git pack invariant.
func Invalid(check string) error {
	return fmt.Errorf("%w: %s", ErrInvalid, check)
}

// ConsumeObject caps output at the checked size, then probes for zlib EOF
// and Adler-32 verification. A malformed stream can yield at most one extra
// byte to the caller, which is never written to dst.
func ConsumeObject(dst io.Writer, src io.Reader, size int64) error {
	n, err := io.Copy(dst, io.LimitReader(src, size))
	if err != nil || n != size {
		return Invalid("short or corrupt object")
	}
	return VerifyObjectEnd(src)
}

// VerifyObjectEnd requires EOF after an inflated object's declared contents.
func VerifyObjectEnd(src io.Reader) error {
	var extra [1]byte
	nExtra, err := io.ReadFull(src, extra[:])
	if nExtra != 0 || err != io.EOF {
		return Invalid("long or corrupt object")
	}
	return nil
}

// ValidateDelta verifies the delta program against its declared source and
// target sizes. An OFS source also has a size available from its pack entry.
func ValidateDelta(r *bufio.Reader, kind byte, ofsBaseSize uint64) (uint64, error) {
	baseSize, err := binary.ReadUvarint(r)
	if err != nil || (kind == OFSDelta && baseSize != ofsBaseSize) {
		return 0, Invalid("delta base length")
	}
	targetSize, err := binary.ReadUvarint(r)
	if err != nil {
		return 0, Invalid("delta target length")
	}

	remaining := targetSize
	for {
		op, err := r.ReadByte()
		if err == io.EOF && remaining == 0 {
			return targetSize, nil
		}
		if err != nil || op == 0 {
			return 0, Invalid("delta opcode or target length")
		}

		length := uint64(op)
		if op&0x80 != 0 {
			offset, copyLength, err := readCopyOperands(r, op)
			if err != nil || offset > baseSize || copyLength > baseSize-offset {
				return 0, Invalid("delta copy operands or range")
			}
			length = copyLength
		} else if _, err := r.Discard(int(op)); err != nil {
			return 0, Invalid("delta insert data")
		}
		if length > remaining {
			return 0, Invalid("delta target length")
		}
		remaining -= length
	}
}

func readCopyOperands(r io.ByteReader, op byte) (uint64, uint64, error) {
	// Bits 0–3 select little-endian offset bytes, and bits 4–6 select
	// little-endian length bytes. An omitted byte contributes zero.
	var operands [8]byte
	for i := range 7 {
		if op&(1<<i) != 0 {
			b, err := r.ReadByte()
			if err != nil {
				return 0, 0, err
			}
			operands[i] = b
		}
	}
	offset := uint64(binary.LittleEndian.Uint32(operands[:4]))
	length := uint64(binary.LittleEndian.Uint32(operands[4:]))
	if length == 0 {
		length = 1 << 16
	}
	return offset, length, nil
}

// ObjectHeader reads a Git pack entry's type and encoded size.
func ObjectHeader(r *bytes.Reader) (byte, uint64, error) {
	b, err := r.ReadByte()
	if err != nil {
		return 0, 0, Invalid("object header")
	}
	kind := (b >> 4) & 7
	size := uint64(b & 15)
	for shift := uint(4); b&128 != 0; shift += 7 {
		b, err = r.ReadByte()
		bits := uint64(b & 127)
		if err != nil || shift >= 64 || bits > ^uint64(0)>>shift {
			return 0, 0, Invalid("object length encoding")
		}
		size |= bits << shift
	}
	return kind, size, nil
}

// OffsetDistance reads the distance to an earlier base from an OFS delta.
func OffsetDistance(r *bytes.Reader, offset int) (int, error) {
	b, err := r.ReadByte()
	distance := int(b & 127)
	for err == nil && b&128 != 0 && distance < offset {
		b, err = r.ReadByte()
		distance = ((distance + 1) << 7) | int(b&127)
	}
	if err != nil || b&128 != 0 || distance == 0 || distance > offset {
		return 0, Invalid("OFS delta offset")
	}
	return distance, nil
}
