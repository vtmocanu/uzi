//go:build brokermemevidence

package memevidence

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// Sizes of the near-cap worker pack: one 32 MiB object (the broker's per-object limit) and three
// 9 MiB ones, so the wire pack is about 59 MiB, under the handler's 64 MiB body cap.
const (
	nearCapBigBytes  = 32 << 20
	nearCapPartBytes = 9 << 20
	nearCapParts     = 3
	// obj50kFiles keeps the worker pack's object count (files, directory trees, the worker tree,
	// the root tree and the commit) under the broker's 50,000-object ceiling.
	obj50kFiles  = 49_000
	obj50kPerDir = 490
)

// EnsurePack builds the worker pack of the given kind on fixture id (if it is not cached) and
// returns the fixture's updated manifest. A worker pack is one commit on the fixture's default
// tip that adds a worker/ directory; it carries exactly the objects a worker would ship: the
// commit, the changed trees and the new blobs, non-thin.
func (b *Builder) EnsurePack(ctx context.Context, id, kind string) (*Manifest, error) {
	switch kind {
	case PackSmall, PackNearCap, PackObj50k:
	default:
		return nil, fmt.Errorf("%w %q", errNoSuchPack, kind)
	}
	m, err := b.loadManifest(id)
	if err != nil {
		return nil, fmt.Errorf("load manifest of fixture %s: %w", id, err)
	}
	if info, ok := m.Packs[kind]; ok {
		if _, err := os.Stat(filepath.Join(b.MetaDir(id), info.File)); err == nil {
			return m, nil
		}
	}
	b.Log("fixture %s: building the %s worker pack", id, kind)
	info, err := b.buildWorkerPack(ctx, m, kind)
	if err != nil {
		return nil, fmt.Errorf("worker pack %s on fixture %s: %w", kind, id, err)
	}
	m.Packs[kind] = info
	if err := b.writeManifest(m); err != nil {
		return nil, err
	}
	return m, nil
}

func (b *Builder) buildWorkerPack(ctx context.Context, m *Manifest, kind string) (PackInfo, error) {
	var info PackInfo
	work, err := os.MkdirTemp(b.Root, "worker-*")
	if err != nil {
		return info, err
	}
	defer os.RemoveAll(work)
	wrepo := filepath.Join(work, "w.git")
	if _, err := b.git(ctx, "", nil, "init", "--bare", "--quiet", wrepo); err != nil {
		return info, err
	}
	abs, err := filepath.Abs(b.RepoDir(m.ID))
	if err != nil {
		return info, err
	}
	// The base objects come from the fixture through an alternate, so the new commit can name
	// them as parent and tree entries and the pack still carries only the new objects.
	if err := os.WriteFile(filepath.Join(wrepo, "objects", "info", "alternates"), []byte(filepath.Join(abs, "objects")+"\n"), 0o644); err != nil {
		return info, err
	}
	seed := sha256.Sum256([]byte("bme-worker-" + m.ID + "-" + kind))
	rnd := newDeterministicBytes(seed)

	err = b.fastImport(ctx, wrepo, func(w *bufio.Writer) error {
		fmt.Fprintf(w, "commit refs/heads/work\nauthor bme <bme@example.invalid> %d +0000\ncommitter bme <bme@example.invalid> %d +0000\ndata 12\nworker delta\nfrom %s\n",
			baseTime+100, baseTime+100, m.BaseTip)
		fiFile(w, "worker/note.txt", []byte("bme worker note\n"))
		switch kind {
		case PackNearCap:
			if err := fiRandomFile(w, "worker/big.bin", nearCapBigBytes, rnd); err != nil {
				return err
			}
			for i := 1; i <= nearCapParts; i++ {
				if err := fiRandomFile(w, fmt.Sprintf("worker/part%d.bin", i), nearCapPartBytes, rnd); err != nil {
					return err
				}
			}
		case PackObj50k:
			for i := range obj50kFiles {
				fiFile(w, fmt.Sprintf("worker/d%03d/f%03d", i/obj50kPerDir, i%obj50kPerDir),
					fmt.Appendf(nil, "bme worker object %06d on %s\n", i, m.ID))
			}
		}
		return nil
	})
	if err != nil {
		return info, err
	}
	tipRaw, err := b.git(ctx, wrepo, nil, "rev-parse", "refs/heads/work")
	if err != nil {
		return info, err
	}
	info.Tip = strings.TrimSpace(string(tipRaw))
	objs, err := b.git(ctx, wrepo, nil, "rev-list", "--objects", "refs/heads/work", "^"+m.BaseTip)
	if err != nil {
		return info, err
	}
	info.File = "worker-" + kind + ".pack"
	out, err := os.Create(filepath.Join(b.MetaDir(m.ID), info.File))
	if err != nil {
		return info, err
	}
	// Non-thin: no --thin, so no delta against an object the pack does not carry.
	cmd := exec.CommandContext(ctx, "git", "-c", "pack.compression=1", "-C", wrepo, "pack-objects", "--stdout", "--quiet")
	cmd.Env = b.env
	cmd.Stdin = bytes.NewReader(objs)
	cmd.Stdout = out
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		_ = out.Close()
		return info, fmt.Errorf("git pack-objects: %w: %s", err, stderr.String())
	}
	if err := out.Close(); err != nil {
		return info, err
	}
	st, err := os.Stat(filepath.Join(b.MetaDir(m.ID), info.File))
	if err != nil {
		return info, err
	}
	info.Bytes = st.Size()
	head := make([]byte, 12)
	f, err := os.Open(filepath.Join(b.MetaDir(m.ID), info.File))
	if err != nil {
		return info, err
	}
	_, err = f.ReadAt(head, 0)
	_ = f.Close()
	if err != nil || !bytes.HasPrefix(head, []byte("PACK")) {
		return info, fmt.Errorf("the worker pack has no pack header: %v", err)
	}
	info.Objects = int(binary.BigEndian.Uint32(head[8:12]))

	// The largest object the pack carries, reconstructed.
	var names bytes.Buffer
	for _, line := range strings.Split(strings.TrimSpace(string(objs)), "\n") {
		if f, _, _ := strings.Cut(line, " "); f != "" {
			names.WriteString(f + "\n")
		}
	}
	sizes, err := b.git(ctx, wrepo, &names, "cat-file", "--batch-check=%(objectsize)")
	if err != nil {
		return info, err
	}
	for _, s := range strings.Fields(string(sizes)) {
		if n, err := strconv.ParseInt(s, 10, 64); err == nil && n > info.LargestObjectBytes {
			info.LargestObjectBytes = n
		}
	}
	return info, nil
}

// fiRandomFile streams an incompressible file of size bytes into a fast-import commit.
func fiRandomFile(w *bufio.Writer, path string, size int, rnd *deterministicBytes) error {
	fmt.Fprintf(w, "M 100644 inline %s\ndata %d\n", path, size)
	chunk := make([]byte, 1<<20)
	for written := 0; written < size; {
		n := min(len(chunk), size-written)
		rnd.fill(chunk[:n])
		if _, err := w.Write(chunk[:n]); err != nil {
			return err
		}
		written += n
	}
	return w.WriteByte('\n')
}
