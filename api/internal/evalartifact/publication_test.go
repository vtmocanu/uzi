package evalartifact

import (
	"bytes"
	"crypto/sha1" //nolint:gosec // Git pack fixture object ID length.
	"errors"
	"testing"
)

func TestPublicationRefusesDeltaAcceptedByUpload(t *testing.T) {
	commit := packedObject(t, commitObject, len(commitText), nil, []byte(commitText))
	instructions := []byte{1, 2, 2, 'a', 'b'}
	delta := packedObject(t, refDelta, len(instructions), bytes.Repeat([]byte{0x33}, sha1.Size), instructions)
	p := Publication{BaseSHA: base, TreeSHA: tree, NeutralSHA: neutral, Pack: packet(2, 2, commit, delta)}
	if err := Validate(t.Context(), p.Patch, p.Pack, p.BaseSHA, p.TreeSHA, p.NeutralSHA); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyPublication(t.Context(), p, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("publication = %v, want unsupported delta refusal", err)
	}
}
