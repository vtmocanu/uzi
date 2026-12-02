//go:build linux

package kube

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
)

func TestHoldoutSeedCopiesOnlyStoppedImageStore(t *testing.T) {
	source := t.TempDir()
	for _, dir := range []string{"image/vfs", "vfs/dir/layer", "containers", "network"} {
		if err := os.MkdirAll(filepath.Join(source, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for name, value := range map[string]string{
		"image/vfs/repositories.json": "exact pinned manifest coordinate",
		"vfs/dir/layer/tool":          "offline tool",
		"containers/old.json":         "stopped runtime state",
		"network/old.db":              "old network state",
	} {
		if err := os.WriteFile(filepath.Join(source, name), []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("tool", filepath.Join(source, "vfs/dir/layer/link")); err != nil {
		t.Fatal(err)
	}
	run := func(t *testing.T, from, maxBytes, maxEntries string) (string, error) {
		t.Helper()
		to := t.TempDir()
		owner := fmt.Sprintf("%d:%d", os.Geteuid(), os.Getegid())
		//nolint:gosec // Fixed script and private synthetic directories.
		cmd := exec.CommandContext(t.Context(), "/bin/bash", "-c", holdoutSeedScript,
			"holdout-image-seed", from, to, maxBytes, maxEntries, owner)
		return filepath.Join(to, "engine"), cmd.Run()
	}
	store, err := run(t, source, "1048576", "100")
	if err != nil {
		t.Fatalf("restore synthetic image store: %v", err)
	}
	root, err := os.OpenRoot(store)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	for name, value := range map[string]string{
		"image/vfs/repositories.json": "exact pinned manifest coordinate",
		"vfs/dir/layer/tool":          "offline tool",
	} {
		got, err := root.ReadFile(name)
		if err != nil || string(got) != value {
			t.Fatalf("restored file %s mismatch: %v", name, err)
		}
	}
	if target, err := root.Readlink("vfs/dir/layer/link"); err != nil || target != "tool" {
		t.Fatalf("layer link was not preserved: %v", err)
	}
	for _, name := range []string{"containers", "network"} {
		if _, err := root.Stat(name); !os.IsNotExist(err) {
			t.Fatalf("runtime state %s reached the private daemon root", name)
		}
	}
	// Cutting at a tar block boundary can produce a valid-looking partial
	// stream. The bootstrap has to measure bytes before any extraction.
	//nolint:gosec // Fixed arguments and a private synthetic directory.
	tar := exec.CommandContext(t.Context(), "tar", "--one-file-system", "--format=pax", "--numeric-owner",
		"--acls", "--xattrs", "--xattrs-include=*", "-C", source, "-cf", "-", "image/vfs", "vfs")
	data, err := tar.Output()
	if err != nil || len(data) <= 512 {
		t.Fatalf("create synthetic transfer: %v", err)
	}
	truncated := strconv.Itoa(len(data) - 512)
	for _, bound := range []struct{ bytes, files string }{{"512", "100"}, {truncated, "100"}, {"1048576", "1"}} {
		if _, err := run(t, source, bound.bytes, bound.files); err == nil {
			t.Fatal("over-budget seed was permitted")
		}
	}
	if err := os.WriteFile(filepath.Join(source, "vfs/dir/layer/with\nnewline"), []byte("one entry"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := run(t, source, "1048576", "8"); err != nil {
		t.Fatalf("embedded filename newline changed entry count: %v", err)
	}
	if _, err := run(t, t.TempDir(), "1048576", "100"); err == nil {
		t.Fatal("missing seed was permitted")
	}
	aliased := t.TempDir()
	for _, name := range []string{"image", "vfs"} {
		if err := os.Symlink(filepath.Join(source, name), filepath.Join(aliased, name)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := run(t, aliased, "1048576", "100"); err == nil {
		t.Fatal("symlink seed root was permitted")
	}
}
