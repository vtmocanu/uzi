// Package gitpacktest builds Git wire-format fixtures for tests.
package gitpacktest

import (
	"bytes"
	"compress/zlib"
	"crypto/sha1" //nolint:gosec // Git pack fixture checksums.
	"encoding/binary"
	"testing"
)

// PackedObject encodes a fixture entry and its zlib-compressed body.
func PackedObject(t *testing.T, kind byte, size int, baseRef, body []byte) []byte {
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

// Packet adds a pack header and a SHA-1 trailer to fixture entries.
func Packet(version, count uint32, objs ...[]byte) []byte {
	p := binary.BigEndian.AppendUint32([]byte("PACK"), version)
	p = binary.BigEndian.AppendUint32(p, count)
	for _, obj := range objs {
		p = append(p, obj...)
	}
	sum := sha1.Sum(p) //nolint:gosec // Git pack fixture trailer.
	return append(p, sum[:]...)
}

// Distance encodes the one- and two-byte offsets used by these fixtures.
func Distance(t *testing.T, distance int) []byte {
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
