// Package holdoutpack fetches and preflights bounded packs for holdout acquisition.
package holdoutpack

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha1" //nolint:gosec // Git SHA-1 pack trailers and object IDs are wire formats.
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/vtmocanu/uzi/api/internal/gitpack"
)

// Limits are trusted caller policy for acquisition, independent of
// the trial artifact and staged tree limits. All fields must be positive.
type Limits struct {
	PackBytes     int    // Entire raw pack, including its checksum.
	Entries       uint32 // All entries, including objects unreachable from the pinned commit.
	ObjectBytes   uint64 // Each inflated entry and each delta's declared base and result.
	InflatedBytes uint64 // Sum of inflated entries plus delta results.
}

// Preflight reads exactly one raw SHA-1 Git pack (version 2 or 3)
// through EOF and returns the captured bytes only on success. The caller must
// remove any transport framing and supply a context-aware reader or otherwise
// arrange to interrupt blocked reads. The function owns neither the reader nor
// its lifetime. It reads at most PackBytes+1 bytes, with the extra byte used
// only to detect overflow. PackBytes must also fit in an int after a seven-bit
// left shift so gitpack.OffsetDistance can decode with no integer overflow.
//
// Budget failures wrap gitpack.ErrTooLarge. Invalid limits wrap gitpack.ErrInvalid, as do
// framing, checksum, and delta program failures. Cancellation returns ctx.Err().
// Other reader errors are wrapped for the caller, and a read with no bytes and
// no error fails with io.ErrNoProgress. Failed acquisitions return nil bytes.
//
// This checks sizes and framing without reconstructing objects. OFS bases must
// name prior entry starts and match their sizes. REF bases may be forward or
// external references and are checked only against the delta's declared base
// size. Ingestion must use these exact bytes, resolve and verify bases and
// object identities under its own resource limits, and verify the pinned commit
// and tree before use. A pack checksum provides integrity, not authentication.
func Preflight(ctx context.Context, src io.Reader, limits Limits) ([]byte, error) {
	const maxPackOffset = int(^uint(0)>>1) >> 7
	if limits.PackBytes <= 0 || limits.PackBytes > maxPackOffset ||
		limits.Entries == 0 || limits.ObjectBytes == 0 || limits.InflatedBytes == 0 {
		return nil, gitpack.Invalid("holdout pack limits")
	}

	pack, err := io.ReadAll(io.LimitReader(holdoutTransportReader{holdoutContextReader{ctx, src}}, int64(limits.PackBytes)+1))
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if len(pack) > limits.PackBytes {
		return nil, fmt.Errorf("%w: compressed pack bytes", gitpack.ErrTooLarge)
	}
	if err != nil {
		return nil, fmt.Errorf("read holdout pack: %w", err)
	}

	err = checkHoldoutPack(ctx, pack, limits)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if err != nil {
		return nil, err
	}
	return pack, nil
}

type holdoutContextReader struct {
	ctx context.Context
	src io.Reader
}

func (r holdoutContextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.src.Read(p)
}

type holdoutTransportReader struct {
	holdoutContextReader
}

func (r holdoutTransportReader) Read(p []byte) (int, error) {
	n, err := r.holdoutContextReader.Read(p)
	if n == 0 && err == nil && len(p) != 0 {
		return 0, io.ErrNoProgress
	}
	return n, err
}

// Keeping io.ByteReader lets zlib stop at the end of each compressed stream.
type holdoutZlibInput struct {
	holdoutContextReader
	raw *bytes.Reader
}

func (r holdoutZlibInput) ReadByte() (byte, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.raw.ReadByte()
}

func checkHoldoutPack(ctx context.Context, pack []byte, limits Limits) error {
	if len(pack) < gitpack.HeaderSize+sha1.Size || string(pack[:4]) != "PACK" {
		return gitpack.Invalid("pack header")
	}
	version := binary.BigEndian.Uint32(pack[4:8])
	if version != 2 && version != 3 {
		return gitpack.Invalid("pack version")
	}
	count := binary.BigEndian.Uint32(pack[8:12])
	if count > limits.Entries {
		return fmt.Errorf("%w: object count", gitpack.ErrTooLarge)
	}
	end := len(pack) - sha1.Size
	h := sha1.New() //nolint:gosec // Git defines this pack's trailer as SHA-1.
	if _, err := io.Copy(h, holdoutContextReader{ctx, bytes.NewReader(pack[:end])}); err != nil {
		return err
	}
	if !bytes.Equal(h.Sum(nil), pack[end:]) {
		return gitpack.Invalid("pack checksum")
	}

	raw := bytes.NewReader(pack[gitpack.HeaderSize:end])
	compressed := holdoutZlibInput{holdoutContextReader{ctx, raw}, raw}
	sizes := make(map[int]uint64)
	var zr io.ReadCloser
	defer func() {
		if zr != nil {
			_ = zr.Close()
		}
	}()
	var deltaInput io.LimitedReader
	deltaReader := bufio.NewReader(&deltaInput)
	remaining := limits.InflatedBytes
	for range count {
		if err := ctx.Err(); err != nil {
			return err
		}
		offset := end - raw.Len()
		kind, size, err := gitpack.ObjectHeader(raw)
		if err != nil {
			return err
		}
		if size > math.MaxInt64 || size > limits.ObjectBytes || size > remaining {
			return fmt.Errorf("%w: inflated entry bytes", gitpack.ErrTooLarge)
		}
		remaining -= size
		baseSize, err := holdoutBaseSize(raw, kind, offset, sizes)
		if err != nil {
			return err
		}
		zlibStart := end - raw.Len()
		// Git pack entries have no preset dictionary.
		if raw.Len() < 2 || pack[zlibStart+1]&0x20 != 0 {
			return gitpack.Invalid("zlib header")
		}
		if zr == nil {
			zr, err = zlib.NewReader(compressed)
		} else {
			err = zr.(zlib.Resetter).Reset(compressed, nil)
		}
		if err != nil {
			return gitpack.Invalid("zlib header")
		}

		inflated := holdoutContextReader{ctx, zr}
		if kind == gitpack.OFSDelta || kind == gitpack.REFDelta {
			deltaInput = io.LimitedReader{R: inflated, N: int64(size)}
			deltaReader.Reset(&deltaInput)
			result, err := checkHoldoutDelta(deltaReader, size, kind, baseSize, limits.ObjectBytes, remaining)
			if err != nil {
				return err
			}
			if deltaInput.N != 0 {
				return gitpack.Invalid("short or corrupt object")
			}
			if err := gitpack.VerifyObjectEnd(inflated); err != nil {
				return err
			}
			remaining -= result
			sizes[offset] = result
		} else {
			if err := gitpack.ConsumeObject(io.Discard, inflated, int64(size)); err != nil {
				return err
			}
			sizes[offset] = size
		}
	}
	if raw.Len() != 0 {
		return gitpack.Invalid("unexpected pack data")
	}
	return nil
}

func holdoutBaseSize(r *bytes.Reader, kind byte, offset int, sizes map[int]uint64) (uint64, error) {
	switch kind {
	case gitpack.CommitObject, gitpack.TreeObject, gitpack.BlobObject, gitpack.TagObject:
		return 0, nil
	case gitpack.OFSDelta:
		distance, err := gitpack.OffsetDistance(r, offset)
		if err != nil {
			return 0, err
		}
		if size, ok := sizes[offset-distance]; ok {
			return size, nil
		}
		return 0, gitpack.Invalid("OFS delta base")
	case gitpack.REFDelta:
		var id [sha1.Size]byte
		if _, err := io.ReadFull(r, id[:]); err != nil || id == [sha1.Size]byte{} {
			return 0, gitpack.Invalid("REF delta base")
		}
		return 0, nil
	default:
		return 0, gitpack.Invalid("object type")
	}
}

func checkHoldoutDelta(r *bufio.Reader, size uint64, kind byte, baseSize, objectLimit, remaining uint64) (uint64, error) {
	if size < gitpack.MinDeltaBytes {
		return 0, gitpack.Invalid("delta length")
	}
	// Peek at both varints to enforce budgets before walking the delta program.
	// gitpack.ValidateDelta then verifies the same sizes against the actual instructions.
	prefix, err := r.Peek(int(min(size, 2*binary.MaxVarintLen64)))
	if err != nil && !errors.Is(err, io.EOF) {
		return 0, gitpack.Invalid("delta size prefix")
	}
	declaredBase, n := binary.Uvarint(prefix)
	if n <= 0 {
		return 0, gitpack.Invalid("delta base length")
	}
	declaredResult, n := binary.Uvarint(prefix[n:])
	if n <= 0 {
		return 0, gitpack.Invalid("delta target length")
	}
	if declaredBase > objectLimit || declaredResult > objectLimit || declaredResult > remaining {
		return 0, fmt.Errorf("%w: delta base or result bytes", gitpack.ErrTooLarge)
	}
	return gitpack.ValidateDelta(r, kind, baseSize)
}
