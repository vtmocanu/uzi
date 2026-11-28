// Package evalartifact validates the byte bounds and Git pack of an eval upload.
package evalartifact

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha1" //nolint:gosec // Git SHA-1 pack trailers and object IDs are wire formats.
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
)

const (
	// MaxPatchBytes and MaxPackBytes apply independently of transport framing.
	MaxPatchBytes = 2 << 20
	MaxPackBytes  = 2 << 20

	// NeutralName, NeutralEmail and NeutralDate are shared by author and committer.
	// Use "@0 +0000" when passing the date to Git's environment.
	NeutralName    = "Uzi Eval"
	NeutralEmail   = "eval@uzi.invalid"
	NeutralDate    = "0 +0000"
	NeutralMessage = "Eval artifact\n"

	maxObjects     = 50_000
	maxObjectBytes = 32 << 20
	maxInflated    = 128 << 20
	packHeaderSize = 12

	commitObject = 1
	treeObject   = 2
	blobObject   = 3
	tagObject    = 4
	ofsDelta     = 6
	refDelta     = 7
)

var (
	// ErrTooLarge indicates a payload or pack budget violation.
	ErrTooLarge = errors.New("eval artifact exceeds size limits")
	// ErrInvalid indicates invalid pack framing or a noncanonical commit.
	ErrInvalid = errors.New("invalid eval artifact")
)

// Validate checks the independent patch and pack caps and binds the pack's
// canonical commit to the expected base, tree, and neutral commit IDs.
// The patch is opaque. REF deltas may refer to absent objects in a thin pack.
// Delta instructions are counted as inflated bytes and are never applied.
func Validate(ctx context.Context, patch, pack []byte, baseSHA, treeSHA, neutralSHA string) error {
	if len(patch) > MaxPatchBytes || len(pack) > MaxPackBytes {
		return ErrTooLarge
	}
	if !canonicalSHA(baseSHA) || !canonicalSHA(treeSHA) || !canonicalSHA(neutralSHA) {
		return invalid("object ID")
	}

	identity := NeutralName + " <" + NeutralEmail + "> " + NeutralDate + "\n"
	commit := []byte("tree " + treeSHA + "\nparent " + baseSHA +
		"\nauthor " + identity + "committer " + identity + "\n" + NeutralMessage)
	return validatePack(ctx, pack, commit, baseSHA, neutralSHA)
}

func canonicalSHA(s string) bool {
	if len(s) != 2*sha1.Size {
		return false
	}
	nonzero := false
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
		nonzero = nonzero || c != '0'
	}
	return nonzero
}

func invalid(check string) error {
	return fmt.Errorf("%w: %s", ErrInvalid, check)
}

func validatePack(ctx context.Context, pack, commit []byte, baseSHA, neutralSHA string) error {
	if len(pack) < packHeaderSize+sha1.Size || string(pack[:4]) != "PACK" {
		return invalid("pack header")
	}
	version := binary.BigEndian.Uint32(pack[4:8])
	if version != 2 && version != 3 {
		return invalid("pack version")
	}
	count := binary.BigEndian.Uint32(pack[8:12])
	if count > maxObjects {
		return fmt.Errorf("%w: object count", ErrTooLarge)
	}

	end := len(pack) - sha1.Size
	sum := sha1.Sum(pack[:end]) //nolint:gosec // Git defines the pack trailer as SHA-1.
	if !bytes.Equal(sum[:], pack[end:]) {
		return invalid("pack checksum")
	}

	// bytes.Reader implements io.ByteReader, so zlib leaves the next object
	// header unread. The Git trailer is kept outside the inflation input.
	r := bytes.NewReader(pack[packHeaderSize:end])
	objects := make(map[int]byte)
	var inflated uint64
	foundCommit := false
	var zr io.ReadCloser
	defer func() {
		if zr != nil {
			_ = zr.Close()
		}
	}()
	for range count {
		if err := ctx.Err(); err != nil {
			return err
		}
		offset := end - r.Len()
		kind, size, err := objectHeader(r)
		if err != nil {
			return err
		}
		if size > maxObjectBytes || size > maxInflated-inflated {
			return fmt.Errorf("%w: inflated bytes", ErrTooLarge)
		}
		baseKind, err := readBase(r, kind, offset, objects, baseSHA, neutralSHA)
		if err != nil {
			return err
		}
		objects[offset] = baseKind

		dst := io.Discard
		var body bytes.Buffer
		if kind == commitObject {
			if foundCommit || size != uint64(len(commit)) {
				return invalid("commit count or length")
			}
			dst = &body
		}

		if zr == nil {
			zr, err = zlib.NewReader(r)
		} else {
			// Reuse the decompressor's window across objects.
			err = zr.(zlib.Resetter).Reset(r, nil)
		}
		if err != nil {
			return invalid("zlib header")
		}
		if err := consumeObject(dst, zr, int64(size)); err != nil {
			return err
		}
		inflated += size

		if kind == commitObject {
			if !bytes.Equal(body.Bytes(), commit) {
				return invalid("neutral commit content")
			}
			h := sha1.New() //nolint:gosec // Git defines this pack's object IDs as SHA-1.
			_, _ = fmt.Fprintf(h, "commit %d%c", size, 0)
			_, _ = h.Write(body.Bytes())
			if hex.EncodeToString(h.Sum(nil)) != neutralSHA {
				return invalid("neutral commit hash")
			}
			foundCommit = true
		}
	}
	if !foundCommit || r.Len() != 0 {
		return invalid("missing commit or unexpected pack data")
	}
	return nil
}

// consumeObject caps output at the checked size, then probes for zlib EOF
// and Adler-32 verification. A malformed stream can yield at most one extra
// byte to the caller, which is never written to dst.
func consumeObject(dst io.Writer, src io.Reader, size int64) error {
	n, err := io.Copy(dst, io.LimitReader(src, size))
	if err != nil || n != size {
		return invalid("short or corrupt object")
	}
	var extra [1]byte
	nExtra, err := io.ReadFull(src, extra[:])
	if nExtra != 0 || err != io.EOF {
		return invalid("long or corrupt object")
	}
	return nil
}

func objectHeader(r *bytes.Reader) (byte, uint64, error) {
	b, err := r.ReadByte()
	if err != nil {
		return 0, 0, invalid("object header")
	}
	kind := (b >> 4) & 7
	size := uint64(b & 15)
	for shift := uint(4); b&128 != 0; shift += 7 {
		b, err = r.ReadByte()
		bits := uint64(b & 127)
		if err != nil || shift >= 64 || bits > ^uint64(0)>>shift {
			return 0, 0, invalid("object length encoding")
		}
		size |= bits << shift
	}
	return kind, size, nil
}

// readBase checks delta framing and rejects deltas rooted in either known commit.
// A REF delta's external base type is opaque without resolving it.
func readBase(r *bytes.Reader, kind byte, offset int, objects map[int]byte, baseSHA, neutralSHA string) (byte, error) {
	switch kind {
	case commitObject, treeObject, blobObject, tagObject:
		return kind, nil
	case refDelta:
		var id [sha1.Size]byte
		if _, err := io.ReadFull(r, id[:]); err != nil || id == [sha1.Size]byte{} {
			return 0, invalid("REF delta base")
		}
		if idHex := hex.EncodeToString(id[:]); idHex == baseSHA || idHex == neutralSHA {
			return 0, invalid("commit delta")
		}
		return refDelta, nil
	case ofsDelta:
		distance, err := offsetDistance(r, offset)
		if err != nil {
			return 0, err
		}
		baseKind, ok := objects[offset-distance]
		if !ok || baseKind == commitObject {
			return 0, invalid("OFS delta base")
		}
		return baseKind, nil
	default:
		return 0, invalid("object type")
	}
}

func offsetDistance(r *bytes.Reader, offset int) (int, error) {
	b, err := r.ReadByte()
	distance := int(b & 127)
	for err == nil && b&128 != 0 && distance < offset {
		b, err = r.ReadByte()
		distance = ((distance + 1) << 7) | int(b&127)
	}
	if err != nil || b&128 != 0 || distance == 0 || distance > offset {
		return 0, invalid("OFS delta offset")
	}
	return distance, nil
}
