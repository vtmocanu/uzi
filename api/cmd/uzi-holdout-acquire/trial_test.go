package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTrialAcquisitionFraming(t *testing.T) {
	header := fmt.Sprintf(`{"repoUrl":"https://example.test/repo","authorization":"Basic fixture","sha":"%s","treeSha":"%s"}`+"\n", strings.Repeat("a", 40), strings.Repeat("b", 40))
	for _, n := range []int{0, maxInput + 1, maxTrialPatchBytes, maxTrialPatchBytes + 1} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			frame := append([]byte(header), bytes.Repeat([]byte{0}, n)...)
			req, ok := readAcquisitionRequest(bytes.NewReader(frame), true)
			if ok != (n <= maxTrialPatchBytes) || (ok && len(req.patch) != n) {
				t.Fatalf("unexpected framing result for %d bytes", n)
			}
		})
	}
}

func TestAcquireTrialReconstructsExactTree(t *testing.T) {
	if root := os.Getenv("UZI_HOLDOUT_FIXTURE_ACQUISITION_ROOT"); root != "" {
		// Invoked as a subprocess by the mounted TLS proof. The network fetch
		// is replaced with a synthetic pack, all ingestion remains production.
		req, ok := readAcquisitionRequest(os.Stdin, true)
		if !ok {
			t.Fatal("invalid fixture acquisition frame")
		}
		pack, err := os.ReadFile(os.Getenv("UZI_HOLDOUT_FIXTURE_PACK")) //nolint:gosec // Test-only synthetic fixture.
		if err != nil {
			t.Fatal(err)
		}
		if result := acquire(t.Context(), root, req, localFetch(pack)); result != success {
			t.Fatalf("fixture acquisition: status %d", result)
		}
		return
	}
	pack, _, pin, _, _ := fixturePack(t)
	src := t.TempDir()
	fixtureGit(t, src, "", "init", "--bare", "--object-format=sha1", "--template=")
	fixtureGit(t, src, string(pack), "unpack-objects", "--strict")
	baseTree := strings.TrimSpace(string(fixtureGit(t, src, "", "rev-parse", pin+"^{tree}")))
	for _, binaryContent := range []bool{false, true} {
		content := "changed text\n"
		if binaryContent {
			content = "\x00changed bytes\n"
		}
		blob := strings.TrimSpace(string(fixtureGit(t, src, content, "hash-object", "-w", "--stdin")))
		tree := strings.TrimSpace(string(fixtureGit(t, src, "100755 blob "+blob+"\tfixture.txt\n", "mktree")))
		patch := fixtureGit(t, src, "", "diff", "--binary", "--full-index", "--no-renames", baseTree, tree)
		root := t.TempDir()
		req := request{sha: pin, treeSHA: tree, patch: patch}
		if got := acquire(t.Context(), root, req, localFetch(pack)); got != success {
			t.Fatalf("reconstruct with binary=%t: status %d", binaryContent, got)
		}
		data := fixtureGit(t, filepath.Join(root, gitName), "", "cat-file", "blob", tree+":fixture.txt")
		if string(data) != content {
			t.Fatal("candidate content differs after reconstruction")
		}
		req.treeSHA = baseTree
		if got := acquire(t.Context(), t.TempDir(), req, localFetch(pack)); got != ingestFailed {
			t.Fatalf("mismatched tree accepted: status %d", got)
		}
	}
	if got := acquire(t.Context(), t.TempDir(), request{sha: pin, treeSHA: baseTree}, localFetch(pack)); got != success {
		t.Fatalf("empty patch failed: status %d", got)
	}
}
