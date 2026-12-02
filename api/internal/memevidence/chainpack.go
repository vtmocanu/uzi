//go:build brokermemevidence

package memevidence

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha1" //nolint:gosec // git object ids are SHA-1
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
)

// Pack object types (pack-format.txt).
const (
	packCommit   = 1
	packTree     = 2
	packBlob     = 3
	packOfsDelta = 6
)

// buildD builds a repository whose one snapshot holds depth+1 versions of a MiB MiB file, each
// version stored as an OFS_DELTA of the one before it, so the longest delta chain in the pack is
// exactly depth. The pack is written by hand: git's own delta search picks bases by size and name
// hash and does not promise a chain of a requested depth, whereas upload-pack reuses a stored
// delta and so serves the chain as stored. Each version differs from the previous one by a
// 64-byte replacement at a pseudo-random offset, so every delta is tiny and every version is
// distinct. The measured depth of what a fetch receives is taken afterwards, by the host replica.
func (b *Builder) buildD(ctx context.Context, repo string, depth, mib int, seed [32]byte) error {
	size := mib << 20
	if size < 4096 {
		return fmt.Errorf("a delta chain needs a file of at least 4 KiB")
	}
	rnd := newDeterministicBytes(seed)
	cur := make([]byte, size)
	rnd.fill(cur)

	packDir := filepath.Join(repo, "objects", "pack")
	tmpPack := filepath.Join(packDir, "tmp-bme.pack")
	f, err := os.Create(tmpPack)
	if err != nil {
		return err
	}
	pw := newPackWriter(f, uint32(depth+1+3))

	names := make([]string, 0, depth+1)
	ids := make([][20]byte, 0, depth+1)
	baseOff := int64(-1)
	for i := 0; i <= depth; i++ {
		if err := ctx.Err(); err != nil {
			_ = f.Close()
			return err
		}
		var off int64
		if i == 0 {
			off = pw.object(packBlob, cur)
		} else {
			at := int(rnd.u64() % uint64(size-64))
			repl := make([]byte, 64)
			rnd.fill(repl)
			delta := makeDelta(size, at, repl)
			copy(cur[at:], repl)
			off = pw.delta(delta, pw.off-baseOff)
		}
		baseOff = off
		names = append(names, fmt.Sprintf("f%03d", i))
		ids = append(ids, gitID("blob", cur))
	}

	var data bytes.Buffer
	for i, n := range names {
		fmt.Fprintf(&data, "100644 %s\x00", n)
		data.Write(ids[i][:])
	}
	dataTree := data.Bytes()
	pw.object(packTree, dataTree)
	dataID := gitID("tree", dataTree)
	var root bytes.Buffer
	fmt.Fprintf(&root, "40000 data\x00")
	root.Write(dataID[:])
	pw.object(packTree, root.Bytes())
	rootID := gitID("tree", root.Bytes())
	commit := fmt.Appendf(nil, "tree %s\nauthor bme <bme@example.invalid> %d +0000\ncommitter bme <bme@example.invalid> %d +0000\n\nD fixture, depth %d, %d MiB files\n",
		hex.EncodeToString(rootID[:]), baseTime, baseTime, depth, mib)
	pw.object(packCommit, commit)
	commitID := gitID("commit", commit)

	sum, err := pw.finish()
	if err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	final := filepath.Join(packDir, "pack-"+hex.EncodeToString(sum)+".pack")
	if err := os.Rename(tmpPack, final); err != nil {
		return err
	}
	// index-pack resolves every delta and so proves the hand-written chain is valid.
	if _, err := b.git(ctx, repo, nil, "index-pack", "--strict", final); err != nil {
		return err
	}
	if _, err := b.git(ctx, repo, nil, "update-ref", "refs/heads/main", hex.EncodeToString(commitID[:])); err != nil {
		return fmt.Errorf("the hand-written pack does not hold the commit it declares: %w", err)
	}
	return nil
}

func (d *deterministicBytes) u64() uint64 { return d.r.Uint64() }

// gitID is the object id of a loose object of the given type and content.
func gitID(typ string, data []byte) [20]byte {
	h := sha1.New() //nolint:gosec // git object ids are SHA-1
	fmt.Fprintf(h, "%s %d\x00", typ, len(data))
	h.Write(data)
	var id [20]byte
	copy(id[:], h.Sum(nil))
	return id
}

// packWriter writes a version-2 pack to w and keeps the running offset and trailer checksum.
type packWriter struct {
	w   io.Writer
	h   hash.Hash
	off int64
	out io.Writer
	err error
}

func newPackWriter(w io.Writer, count uint32) *packWriter {
	h := sha1.New() //nolint:gosec // the pack trailer is SHA-1
	p := &packWriter{w: w, h: h, out: io.MultiWriter(w, h)}
	hdr := []byte{'P', 'A', 'C', 'K', 0, 0, 0, 2, byte(count >> 24), byte(count >> 16), byte(count >> 8), byte(count)}
	p.write(hdr)
	return p
}

func (p *packWriter) write(b []byte) {
	if p.err != nil {
		return
	}
	n, err := p.out.Write(b)
	p.off += int64(n)
	p.err = err
}

// entryHeader encodes an object's type and size.
func entryHeader(typ byte, size uint64) []byte {
	c := typ<<4 | byte(size&0x0f)
	size >>= 4
	var b []byte
	for size != 0 {
		b = append(b, c|0x80)
		c = byte(size & 0x7f)
		size >>= 7
	}
	return append(b, c)
}

func deflate(data []byte) []byte {
	var buf bytes.Buffer
	zw, _ := zlib.NewWriterLevel(&buf, zlib.BestSpeed)
	_, _ = zw.Write(data)
	_ = zw.Close()
	return buf.Bytes()
}

// object writes a whole object and returns its offset in the pack.
func (p *packWriter) object(typ byte, data []byte) int64 {
	off := p.off
	p.write(entryHeader(typ, uint64(len(data))))
	p.write(deflate(data))
	return off
}

// delta writes an OFS_DELTA entry whose base lies back bytes before this entry.
func (p *packWriter) delta(delta []byte, back int64) int64 {
	off := p.off
	p.write(entryHeader(packOfsDelta, uint64(len(delta))))
	p.write(encodeOfs(uint64(back)))
	p.write(deflate(delta))
	return off
}

// encodeOfs is the negative-offset encoding of an OFS_DELTA base (the one in git's pack-objects).
func encodeOfs(d uint64) []byte {
	var tmp [10]byte
	i := len(tmp) - 1
	tmp[i] = byte(d & 0x7f)
	for d >>= 7; d != 0; d >>= 7 {
		d--
		i--
		tmp[i] = 0x80 | byte(d&0x7f)
	}
	return tmp[i:]
}

// finish writes the trailer checksum and returns it.
func (p *packWriter) finish() ([]byte, error) {
	sum := p.h.Sum(nil)
	if p.err == nil {
		_, p.err = p.w.Write(sum)
	}
	return sum, p.err
}

func varint(b []byte, n uint64) []byte {
	for n >= 0x80 {
		b = append(b, byte(n)|0x80)
		n >>= 7
	}
	return append(b, byte(n))
}

// makeDelta is a git delta that turns a size-byte source into a same-size target equal to the
// source except for repl written at offset at.
func makeDelta(size, at int, repl []byte) []byte {
	d := varint(nil, uint64(size))
	d = varint(d, uint64(size))
	d = appendCopy(d, 0, at)
	d = append(d, byte(len(repl)))
	d = append(d, repl...)
	return appendCopy(d, at+len(repl), size-at-len(repl))
}

// appendCopy appends copy instructions for [off, off+n), at most 0xffffff bytes each.
func appendCopy(d []byte, off, n int) []byte {
	for n > 0 {
		c := min(n, 0xffffff)
		cmd := byte(0x80)
		var args []byte
		for i := range 4 {
			if v := byte(off >> (8 * i)); v != 0 {
				cmd |= 1 << i
				args = append(args, v)
			}
		}
		for i := range 3 {
			if v := byte(c >> (8 * i)); v != 0 {
				cmd |= 0x10 << i
				args = append(args, v)
			}
		}
		d = append(d, cmd)
		d = append(d, args...)
		off += c
		n -= c
	}
	return d
}
