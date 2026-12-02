// Package evalartifact validates the byte bounds and Git pack of an eval upload.
package evalartifact

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha1" //nolint:gosec // Git SHA-1 pack trailers and object IDs are wire formats.
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"

	"github.com/vtmocanu/uzi/api/internal/gitpack"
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
)

var (
	// ErrTooLarge indicates a payload or pack budget violation.
	ErrTooLarge = gitpack.ErrTooLarge
	// ErrInvalid indicates invalid pack framing or a noncanonical commit.
	ErrInvalid = gitpack.ErrInvalid
)

// Validate checks the independent patch and pack caps and binds the pack's
// canonical commit to the expected base, tree, and neutral commit IDs.
// The patch is opaque. REF deltas may refer to absent objects in a thin pack.
// Delta instructions are validated without applying them. An unresolved REF
// base's object type and actual size are opaque.
func Validate(ctx context.Context, patch, pack []byte, baseSHA, treeSHA, neutralSHA string) error {
	return validate(ctx, patch, pack, baseSHA, treeSHA, neutralSHA, nil)
}

type objectSink func(kind byte, body []byte) error

func validate(ctx context.Context, patch, pack []byte, baseSHA, treeSHA, neutralSHA string, sink objectSink) error {
	if len(patch) > MaxPatchBytes || len(pack) > MaxPackBytes {
		return ErrTooLarge
	}
	if !canonicalSHA(baseSHA) || !canonicalSHA(treeSHA) || !canonicalSHA(neutralSHA) {
		return gitpack.Invalid("object ID")
	}

	identity := NeutralName + " <" + NeutralEmail + "> " + NeutralDate + "\n"
	commit := []byte("tree " + treeSHA + "\nparent " + baseSHA +
		"\nauthor " + identity + "committer " + identity + "\n" + NeutralMessage)
	return validatePack(ctx, pack, commit, baseSHA, neutralSHA, sink)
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

type packObject struct {
	kind byte
	size uint64
}

func validatePack(ctx context.Context, pack, commit []byte, baseSHA, neutralSHA string, sink objectSink) error {
	if len(pack) < gitpack.HeaderSize+sha1.Size || string(pack[:4]) != "PACK" {
		return gitpack.Invalid("pack header")
	}
	version := binary.BigEndian.Uint32(pack[4:8])
	if version != 2 && version != 3 {
		return gitpack.Invalid("pack version")
	}
	count := binary.BigEndian.Uint32(pack[8:12])
	if count > maxObjects {
		return fmt.Errorf("%w: object count", ErrTooLarge)
	}

	end := len(pack) - sha1.Size
	sum := sha1.Sum(pack[:end]) //nolint:gosec // Git defines the pack trailer as SHA-1.
	if !bytes.Equal(sum[:], pack[end:]) {
		return gitpack.Invalid("pack checksum")
	}

	// bytes.Reader implements io.ByteReader, so zlib leaves the next object
	// header unread. The Git trailer is kept outside the inflation input.
	r := bytes.NewReader(pack[gitpack.HeaderSize:end])
	objects := make(map[int]packObject)
	var deltaInput io.LimitedReader
	deltaReader := bufio.NewReader(&deltaInput)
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
		kind, size, err := gitpack.ObjectHeader(r)
		if err != nil {
			return err
		}
		if size > maxObjectBytes || size > maxInflated-inflated {
			return fmt.Errorf("%w: inflated bytes", ErrTooLarge)
		}
		if sink != nil && kind != gitpack.CommitObject && kind != gitpack.TreeObject && kind != gitpack.BlobObject {
			return gitpack.Invalid("unsupported publication pack object")
		}
		base, err := readBase(r, kind, offset, objects, baseSHA, neutralSHA)
		if err != nil {
			return err
		}

		dst := io.Discard
		var body bytes.Buffer
		if kind == gitpack.CommitObject {
			if foundCommit || size != uint64(len(commit)) {
				return gitpack.Invalid("commit count or length")
			}
			dst = &body
		}

		if sink != nil {
			dst = &body
		}

		if zr == nil {
			zr, err = zlib.NewReader(r)
		} else {
			// Reuse the decompressor's window across objects.
			err = zr.(zlib.Resetter).Reset(r, nil)
		}
		if err != nil {
			return gitpack.Invalid("zlib header")
		}
		object := packObject{kind: kind, size: size}
		if kind == gitpack.OFSDelta || kind == gitpack.REFDelta {
			if size < gitpack.MinDeltaBytes {
				return gitpack.Invalid("delta length")
			}
			deltaInput = io.LimitedReader{R: zr, N: int64(size)}
			deltaReader.Reset(&deltaInput)
			targetSize, err := gitpack.ValidateDelta(deltaReader, kind, base.size)
			if err != nil {
				return err
			}
			if deltaInput.N != 0 {
				return gitpack.Invalid("short or corrupt object")
			}
			if err := gitpack.VerifyObjectEnd(zr); err != nil {
				return err
			}
			object = packObject{kind: base.kind, size: targetSize}
		} else if err := gitpack.ConsumeObject(dst, zr, int64(size)); err != nil {
			return err
		}
		objects[offset] = object
		inflated += size

		if kind == gitpack.CommitObject {
			if !bytes.Equal(body.Bytes(), commit) {
				return gitpack.Invalid("neutral commit content")
			}
			h := sha1.New() //nolint:gosec // Git defines this pack's object IDs as SHA-1.
			_, _ = fmt.Fprintf(h, "commit %d%c", size, 0)
			_, _ = h.Write(body.Bytes())
			if hex.EncodeToString(h.Sum(nil)) != neutralSHA {
				return gitpack.Invalid("neutral commit hash")
			}
			foundCommit = true
		}
		if sink != nil {
			if err := sink(kind, body.Bytes()); err != nil {
				return err
			}
		}
	}
	if !foundCommit || r.Len() != 0 {
		return gitpack.Invalid("missing commit or unexpected pack data")
	}
	return nil
}

// readBase checks delta framing and rejects deltas rooted in either known commit.
// A REF delta's external base type is opaque without resolving it.
func readBase(r *bytes.Reader, kind byte, offset int, objects map[int]packObject, baseSHA, neutralSHA string) (packObject, error) {
	switch kind {
	case gitpack.CommitObject, gitpack.TreeObject, gitpack.BlobObject, gitpack.TagObject:
		return packObject{kind: kind}, nil
	case gitpack.REFDelta:
		var id [sha1.Size]byte
		if _, err := io.ReadFull(r, id[:]); err != nil || id == [sha1.Size]byte{} {
			return packObject{}, gitpack.Invalid("REF delta base")
		}
		if idHex := hex.EncodeToString(id[:]); idHex == baseSHA || idHex == neutralSHA {
			return packObject{}, gitpack.Invalid("commit delta")
		}
		return packObject{kind: gitpack.REFDelta}, nil
	case gitpack.OFSDelta:
		distance, err := gitpack.OffsetDistance(r, offset)
		if err != nil {
			return packObject{}, err
		}
		base, ok := objects[offset-distance]
		if !ok || base.kind == gitpack.CommitObject {
			return packObject{}, gitpack.Invalid("OFS delta base")
		}
		return base, nil
	default:
		return packObject{}, gitpack.Invalid("object type")
	}
}
