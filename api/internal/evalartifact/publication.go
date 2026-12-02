package evalartifact

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"
	"github.com/go-git/go-git/v5/storage/memory"

	"github.com/vtmocanu/uzi/api/internal/gitpack"
)

var ErrPublicationCredential = errors.New("eval artifact contains repository credential")

type Publication struct {
	BaseSHA, TreeSHA, NeutralSHA string
	Patch, Pack                  []byte
	PAT                          string
}

// VerifyPublication validates the neutral pack and proves that applying the supported
// patch to the pinned snapshot yields the candidate tree. The only external objects
// eligible for candidate connectivity are in the pinned base's tree closure.
func VerifyPublication(ctx context.Context, p Publication, base storer.EncodedObjectStorer) (*memory.Storage, error) {
	incoming := memory.NewStorage()
	packed := make(map[plumbing.Hash]bool)
	if err := validate(ctx, p.Patch, p.Pack, p.BaseSHA, p.TreeSHA, p.NeutralSHA, func(kind byte, body []byte) error {
		o := &plumbing.MemoryObject{}
		switch kind {
		case gitpack.CommitObject:
			o.SetType(plumbing.CommitObject)
		case gitpack.TreeObject:
			o.SetType(plumbing.TreeObject)
		case gitpack.BlobObject:
			o.SetType(plumbing.BlobObject)
		default:
			return gitpack.Invalid("unsupported publication object type")
		}
		_, _ = o.Write(body)
		id := o.Hash()
		if packed[id] {
			return gitpack.Invalid("duplicate packed object")
		}
		packed[id] = true
		_, err := incoming.SetEncodedObject(o)
		return err
	}); err != nil {
		return nil, err
	}
	delete(packed, plumbing.NewHash(p.NeutralSHA))
	parent, err := object.GetCommit(base, plumbing.NewHash(p.BaseSHA))
	if err != nil {
		return nil, gitpack.Invalid("pinned base commit unavailable")
	}
	old := treeWalk{ctx: ctx, source: base, objects: memory.NewStorage(), files: make(map[string]fileEntry), trees: make(map[plumbing.Hash][]object.TreeEntry)}
	if err := old.walk(parent.TreeHash, "", 0); err != nil {
		return nil, err
	}
	next := treeWalk{ctx: ctx, source: incoming, fallback: old.objects, objects: incoming,
		files: make(map[string]fileEntry), trees: make(map[plumbing.Hash][]object.TreeEntry), packed: packed}
	if err := next.walk(plumbing.NewHash(p.TreeSHA), "", 0); err != nil {
		return nil, err
	}
	if len(packed) != 0 {
		return nil, gitpack.Invalid("unrelated packed objects")
	}

	changes := make(map[string]fileChange)
	for path, before := range old.files {
		if after := next.files[path]; before != after {
			changes[path] = fileChange{before: before, after: after}
		}
	}
	for path, after := range next.files {
		if _, ok := old.files[path]; !ok {
			changes[path] = fileChange{after: after}
		}
	}
	if err := checkPatch(ctx, p.Patch, changes, old.objects, next.objects, p.PAT); err != nil {
		return nil, err
	}
	return incoming, ctx.Err()
}

type fileEntry struct {
	id   plumbing.Hash
	mode filemode.FileMode
}

type treeWalk struct {
	ctx       context.Context
	source    storer.EncodedObjectStorer
	fallback  storer.EncodedObjectStorer
	objects   *memory.Storage
	files     map[string]fileEntry
	trees     map[plumbing.Hash][]object.TreeEntry
	packed    map[plumbing.Hash]bool
	entries   int
	pathBytes int
}

func (w *treeWalk) get(kind plumbing.ObjectType, id plumbing.Hash) (plumbing.EncodedObject, error) {
	o, err := w.source.EncodedObject(kind, id)
	if errors.Is(err, plumbing.ErrObjectNotFound) && w.fallback != nil {
		o, err = w.fallback.EncodedObject(kind, id)
	}
	if err != nil || id.IsZero() || o.Hash() != id || o.Type() != kind {
		return nil, gitpack.Invalid("tree closure object unavailable")
	}
	delete(w.packed, id)
	_, err = w.objects.SetEncodedObject(o)
	return o, err
}

func (w *treeWalk) walk(id plumbing.Hash, dir string, depth int) error {
	if depth > 64 {
		return ErrTooLarge
	}
	if err := w.ctx.Err(); err != nil {
		return err
	}
	entries, err := w.treeEntries(id)
	if err != nil {
		return err
	}
	if depth != 0 && len(entries) == 0 {
		return gitpack.Invalid("empty subtree")
	}
	if len(entries) > maxObjects-w.entries {
		return ErrTooLarge
	}
	w.entries += len(entries)
	for _, entry := range entries {
		if err := w.ctx.Err(); err != nil {
			return err
		}
		name := entry.Name
		pathLen := len(dir) + len(name)
		w.pathBytes += pathLen
		if pathLen > 4096 || w.pathBytes > 16<<20 {
			return ErrTooLarge
		}
		path := dir + name
		switch entry.Mode {
		case filemode.Dir:
			if err := w.walk(entry.Hash, path+"/", depth+1); err != nil {
				return err
			}
		case filemode.Regular, filemode.Executable, filemode.Symlink:
			if _, err := w.get(plumbing.BlobObject, entry.Hash); err != nil {
				return err
			}
			w.files[path] = fileEntry{id: entry.Hash, mode: entry.Mode}
		default:
			return gitpack.Invalid("unsupported tree entry mode")
		}
	}
	return nil
}

// Decode and hash each distinct tree once. A shared subtree still consumes
// the traversal entry and path budgets each time it occurs at a new path.
func (w *treeWalk) treeEntries(id plumbing.Hash) ([]object.TreeEntry, error) {
	if entries, ok := w.trees[id]; ok {
		return entries, nil
	}
	o, err := w.get(plumbing.TreeObject, id)
	if err != nil {
		return nil, err
	}
	if o.Size() > 4<<20 {
		return nil, ErrTooLarge
	}
	var tree object.Tree
	if err := tree.Decode(o); err != nil {
		return nil, gitpack.Invalid("tree encoding")
	}
	if len(tree.Entries) > maxObjects-w.entries {
		return nil, ErrTooLarge
	}
	var canonical plumbing.MemoryObject
	if err := tree.Encode(&canonical); err != nil || canonical.Hash() != id {
		return nil, gitpack.Invalid("noncanonical tree")
	}
	names := make(map[string]bool, len(tree.Entries))
	for _, entry := range tree.Entries {
		name := entry.Name
		if names[name] || name == "." || name == ".." || strings.EqualFold(name, ".git") || strings.Contains(name, "/") {
			return nil, gitpack.Invalid("tree path")
		}
		names[name] = true
	}
	w.trees[id] = tree.Entries
	return tree.Entries, nil
}

func containsPAT(data []byte, pat string) bool {
	return pat != "" && bytes.Contains(data, []byte(pat))
}

func readPatchBlob(s storer.EncodedObjectStorer, entry fileEntry, remaining *int64) ([]byte, error) {
	if entry.id.IsZero() {
		return nil, nil
	}
	o, err := s.EncodedObject(plumbing.BlobObject, entry.id)
	if err != nil {
		return nil, err
	}
	if o.Size() < 0 || o.Size() > *remaining {
		return nil, ErrTooLarge
	}
	*remaining -= o.Size()
	r, err := o.Reader()
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	return io.ReadAll(io.LimitReader(r, o.Size()))
}
