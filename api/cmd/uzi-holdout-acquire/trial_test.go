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
	const headerCap = 16 << 10
	const patchCap = 2 << 20
	header := trialHeader(strings.Repeat("a", 40), strings.Repeat("b", 40))
	for _, tc := range []struct {
		name       string
		headerSize int
		patchSize  int
		want       bool
	}{
		{"empty patch", len(header), 0, true},
		{"patch exceeds header limit", len(header), headerCap + 1, true},
		{"both at limit", headerCap, patchCap, true},
		{"patch over limit", len(header), patchCap + 1, false},
		{"header over limit", headerCap + 1, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			paddedHeader := strings.Repeat(" ", tc.headerSize-len(header)) + header
			patch := bytes.Repeat([]byte{0, 0xff}, (tc.patchSize+1)/2)[:tc.patchSize]
			req, ok := readAcquisitionRequest(bytes.NewReader(append([]byte(paddedHeader), patch...)), true)
			if ok != tc.want {
				t.Fatalf("frame accepted = %t, want %t", ok, tc.want)
			}
			if ok && !bytes.Equal(req.patch, patch) {
				t.Fatalf("framing changed a patch of %d bytes", len(patch))
			}
		})
	}
}

func trialHeader(pin, tree string) string {
	return fmt.Sprintf(`{"repoUrl":"https://example.test/repo","authorization":"Basic fixture","sha":"%s","treeSha":"%s"}`+"\n", pin, tree)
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
	src, baseTree := unpackTrialFixture(t, pack, pin)
	for _, tc := range []struct {
		name, content string
		largePatch    bool
	}{
		{"text", strings.Repeat("changed text\n", 2048), true},
		{"binary", "\x00changed bytes\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blob := strings.TrimSpace(string(fixtureGit(t, src, tc.content, "hash-object", "-w", "--stdin")))
			tree := strings.TrimSpace(string(fixtureGit(t, src, "100755 blob "+blob+"\tfixture.txt\n", "mktree")))
			patch := fixtureGit(t, src, "", "diff", "--binary", "--full-index", "--no-renames", baseTree, tree)
			if tc.largePatch && len(patch) <= 16<<10 {
				t.Fatalf("fixture patch is only %d bytes", len(patch))
			}
			req, ok := readAcquisitionRequest(bytes.NewReader(append([]byte(trialHeader(pin, tree)), patch...)), true)
			if !ok {
				t.Fatal("valid Git patch frame rejected")
			}
			root := t.TempDir()
			if got := acquire(t.Context(), root, req, localFetch(pack)); got != success {
				t.Fatalf("reconstruction status %d, want success", got)
			}
			data := fixtureGit(t, filepath.Join(root, gitName), "", "cat-file", "blob", tree+":fixture.txt")
			if string(data) != tc.content {
				t.Fatal("candidate content differs after reconstruction")
			}
			req.treeSHA = baseTree
			requireTrialIngestFailure(t, req, pack)
		})
	}
	if got := acquire(t.Context(), t.TempDir(), request{sha: pin, treeSHA: baseTree}, localFetch(pack)); got != success {
		t.Fatalf("empty patch failed: status %d", got)
	}
}

func TestAcquireTrialRejectsDifferentPinnedBase(t *testing.T) {
	pack, _, pin, _, _ := fixturePack(t)
	src, baseTree := unpackTrialFixture(t, pack, pin)
	fixtureTree := func(content string) string {
		blob := strings.TrimSpace(string(fixtureGit(t, src, content, "hash-object", "-w", "--stdin")))
		return strings.TrimSpace(string(fixtureGit(t, src, "100644 blob "+blob+"\tfixture.txt\n", "mktree")))
	}
	candidate := fixtureTree("candidate content\n")
	changedBase := fixtureTree("different base\n")
	commit := fmt.Sprintf("tree %s\nauthor Test <test@example.test> 1 +0000\ncommitter Test <test@example.test> 1 +0000\n\nother base\n", changedBase)
	other := strings.TrimSpace(string(fixtureGit(t, src, commit, "hash-object", "-w", "-t", "commit", "--stdin")))
	both := fixtureGit(t, src, pin+"\n"+other+"\n", "pack-objects", "--stdout", "--revs")
	patch := fixtureGit(t, src, "", "diff", "--binary", "--full-index", "--no-renames", baseTree, candidate)

	for _, req := range []request{
		{sha: pin, treeSHA: candidate, patch: patch},
		{sha: other, treeSHA: changedBase},
	} {
		if got := acquire(t.Context(), t.TempDir(), req, localFetch(both)); got != success {
			t.Fatalf("control acquisition for %s failed: status %d", req.sha, got)
		}
	}
	requireTrialIngestFailure(t, request{sha: other, treeSHA: candidate, patch: patch}, both)
}

func TestAcquireTrialBoundsAggregateBinaryExpansion(t *testing.T) {
	pack, _, pin, baseBlob, _ := fixturePack(t)
	src, baseTree := unpackTrialFixture(t, pack, pin)
	body := strings.Repeat("\x00", 8<<20)
	blob := strings.TrimSpace(string(fixtureGit(t, src, body, "hash-object", "-w", "--stdin")))
	extra := strings.TrimSpace(string(fixtureGit(t, src, "\x00", "hash-object", "-w", "--stdin")))
	entries := "100644 blob " + baseBlob + "\tfixture.txt\n"
	for i := range 8 {
		entries += fmt.Sprintf("100644 blob %s\tcopy-%d.bin\n", blob, i)
	}

	for _, tc := range []struct {
		name, entries string
		want          status
	}{
		{"at limit", entries, success},
		{"one inflated byte over", entries + "100644 blob " + extra + "\textra.bin\n", ingestFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree := strings.TrimSpace(string(fixtureGit(t, src, tc.entries, "mktree")))
			patch := fixtureGit(t, src, "", "diff", "--binary", "--full-index", "--no-renames", baseTree, tree)
			if len(patch) <= 16<<10 || len(patch) >= 2<<20 || bytes.Count(patch, []byte("\nliteral 8388608\n")) != 8 {
				t.Fatalf("unexpected binary expansion fixture (%d transport bytes)", len(patch))
			}
			req, ok := readAcquisitionRequest(bytes.NewReader(append([]byte(trialHeader(pin, tree)), patch...)), true)
			if !ok {
				t.Fatal("binary patch frame rejected before expansion check")
			}
			if tc.want == ingestFailed {
				// Git accepts the patch and writes the expected tree. Acquisition
				// must still refuse it because the aggregate exceeds the cap.
				fixtureGit(t, src, "", "read-tree", pin)
				fixtureGit(t, src, string(patch), "apply", "--cached", "--binary", "-")
				if got := string(fixtureGit(t, src, "", "write-tree")); got != tree+"\n" {
					t.Fatal("Git did not reconstruct the over-budget fixture")
				}
				requireTrialIngestFailure(t, req, pack)
				return
			}
			if got := acquire(t.Context(), t.TempDir(), req, localFetch(pack)); got != tc.want {
				t.Fatalf("acquisition at expansion limit: status %d, want %d", got, tc.want)
			}
		})
	}
}

func unpackTrialFixture(t *testing.T, pack []byte, pin string) (dir, tree string) {
	t.Helper()
	dir = t.TempDir()
	fixtureGit(t, dir, "", "init", "--bare", "--object-format=sha1", "--template=")
	fixtureGit(t, dir, string(pack), "unpack-objects", "--strict")
	return dir, strings.TrimSpace(string(fixtureGit(t, dir, "", "rev-parse", pin+"^{tree}")))
}

func requireTrialIngestFailure(t *testing.T, req request, pack []byte) {
	t.Helper()
	root := t.TempDir()
	if got := acquire(t.Context(), root, req, localFetch(pack)); got != ingestFailed {
		t.Fatalf("acquisition status %d, want ingest failure", got)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatal("failed reconstruction left partial output")
	}
}
