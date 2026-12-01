package holdoutpack

import (
	"bytes"
	"context"
	"crypto/sha1" //nolint:gosec // Git SHA-1 object IDs are the wire format.
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/gitpack"
	"github.com/vtmocanu/uzi/api/internal/gitpack/gitpacktest"
)

func holdoutFixturePack(t *testing.T) (pin string, pack []byte, limits Limits) {
	t.Helper()
	blob := []byte("hello\n")
	blobID := holdoutFixtureID("blob", blob)
	tree := append([]byte("100644 hello.txt\x00"), blobID[:]...)
	treeID := holdoutFixtureID("tree", tree)
	commit := fmt.Appendf(nil, "tree %x\nauthor Test <test@example.com> 1 +0000\ncommitter Test <test@example.com> 1 +0000\n\nfixture\n", treeID)
	commitID := holdoutFixtureID("commit", commit)
	pack = gitpacktest.Packet(2, 3,
		gitpacktest.PackedObject(t, gitpack.CommitObject, len(commit), nil, commit),
		gitpacktest.PackedObject(t, gitpack.TreeObject, len(tree), nil, tree),
		gitpacktest.PackedObject(t, gitpack.BlobObject, len(blob), nil, blob),
	)
	return fmt.Sprintf("%x", commitID), pack, Limits{
		PackBytes: len(pack), Entries: 3, ObjectBytes: uint64(len(commit)),
		InflatedBytes: uint64(len(commit) + len(tree) + len(blob)),
	}
}

func holdoutFixtureID(kind string, data []byte) [20]byte {
	return sha1.Sum(append(fmt.Appendf(nil, "%s %d\x00", kind, len(data)), data...)) //nolint:gosec // Git object ID.
}

func holdoutFixtureLine(payload string) string {
	return fmt.Sprintf("%04x%s", len(payload)+4, payload)
}

func holdoutFixtureAdvertisement(pin, caps string) string {
	return holdoutFixtureLine("# service=git-upload-pack\n") + "0000" +
		holdoutFixtureLine(pin+" HEAD\x00"+caps+"\n") + "0000"
}

func holdoutFixtureServer(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *x509.CertPool) {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	return server, roots
}

func TestFetchHoldoutPackColdHTTPS(t *testing.T) {
	pin, pack, limits := holdoutFixturePack(t)
	const auth = "Basic Zml4dHVyZTpwYXNzd29yZA=="
	advertisement := holdoutFixtureAdvertisement(pin, "side-band-64k object-format=sha1")
	// Split the pack and put progress between its pieces. The raw pack, object
	// count, largest object and aggregate inflation are identical in every case.
	start := "0008NAK\n" + holdoutFixtureLine("\x01"+string(pack[:12]))
	end := holdoutFixtureLine("\x01"+string(pack[12:])) + "0000"
	progress := holdoutFixtureLine("\x02counting objects\n")
	exact := int64(len(advertisement) + len(start) + len(progress) + len(end))
	for _, tc := range []struct {
		name       string
		progress   string
		budget     int64
		advertOnly bool
	}{
		{"exact cumulative budget", progress, exact, false},
		{"overflow by one at final flush", progress, exact - 1, false},
		{"progress exhausts transport budget", strings.Repeat(progress, 128), exact, false},
		{"discovery exhausts transport budget", progress, int64(len(advertisement) - 1), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			server, roots := holdoutFixtureServer(t, func(w http.ResponseWriter, r *http.Request) {
				step := requests.Add(1)
				if r.TLS == nil || r.Header.Get("Authorization") != auth ||
					r.Header.Get("Git-Protocol") != "version=0" || r.Header.Get("Accept-Encoding") != "identity" {
					t.Error("unexpected TLS or request headers")
				}
				switch r.Method + " " + r.URL.RequestURI() {
				case "GET /repo.git/info/refs?service=git-upload-pack":
					if step != 1 {
						t.Error("discovery was not the first request")
					}
					w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
					// Flush before writing so net/http cannot supply Content-Length.
					w.(http.Flusher).Flush()
					_, _ = io.WriteString(w, advertisement)
				case "POST /repo.git/git-upload-pack":
					data, err := io.ReadAll(r.Body)
					want := holdoutFixtureLine("want "+pin+" side-band-64k\n") + "00000009done\n"
					if step != 2 || err != nil || string(data) != want ||
						r.Header.Get("Content-Type") != "application/x-git-upload-pack-request" {
						t.Error("unexpected upload-pack request")
					}
					w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
					_, _ = io.WriteString(w, start)
					w.(http.Flusher).Flush()
					_, _ = io.WriteString(w, tc.progress)
					_, _ = io.WriteString(w, end)
				default:
					t.Error("unexpected fetch path")
					w.WriteHeader(http.StatusNotFound)
				}
			})
			got, err := Fetch(t.Context(), server.URL+"/repo.git", auth, pin, roots, tc.budget, limits)
			if tc.name == "exact cumulative budget" {
				if err != nil || got == nil || !bytes.Equal(got.Pack, pack) || len(got.Shallow) != 0 {
					t.Fatalf("fetch did not return the original %d bytes: %v", len(pack), err)
				}
			} else if got != nil || !errors.Is(err, errHoldoutFetchBytes) {
				t.Fatalf("got result=%t and %v, want transport budget failure", got != nil, err)
			}
			wantRequests := int32(2)
			if tc.advertOnly {
				wantRequests = 1
			}
			if count := requests.Load(); count != wantRequests {
				t.Fatalf("sent %d requests, want %d", count, wantRequests)
			}
		})
	}
}

func TestFetchHoldoutPackRejectsUnsupportedProtocol(t *testing.T) {
	pin, pack, limits := holdoutFixturePack(t)
	advertisement := holdoutFixtureAdvertisement(pin, "side-band-64k")
	result := "0008NAK\n" + holdoutFixtureLine("\x01"+string(pack)) + "0000"
	shallow := holdoutFixtureAdvertisement(pin, "side-band-64k shallow")
	fallback := holdoutFixtureAdvertisement(strings.Repeat("1", 40), "side-band-64k shallow")
	boundary := holdoutFixtureLine("shallow " + pin + "\n")
	var oversized strings.Builder
	for i := 1; i <= maxHoldoutShallow+1; i++ {
		oversized.WriteString(holdoutFixtureLine(fmt.Sprintf("shallow %040x\n", i)))
	}
	for _, tc := range []struct {
		name, advert, response string
	}{
		{"v2", "000eversion 2\n0000", result},
		{"sha256", holdoutFixtureAdvertisement(pin, "side-band-64k object-format=sha256"), result},
		{"pin unavailable", holdoutFixtureAdvertisement(strings.Repeat("1", 40), "side-band-64k"), result},
		{"sideband unavailable", holdoutFixtureAdvertisement(pin, "side-band"), result},
		{"advertisement trailing byte", advertisement + "x", result},
		{"missing shallow flush", shallow, boundary + result},
		{"duplicate shallow commit", shallow, boundary + boundary + "0000" + result},
		{"unexpected shallow commit at depth one", shallow, holdoutFixtureLine("shallow "+strings.Repeat("1", 40)+"\n") + "0000" + result},
		{"zero shallow ID", fallback, holdoutFixtureLine("shallow "+strings.Repeat("0", 40)+"\n") + "0000" + result},
		{"unshallow in cold fetch", shallow, holdoutFixtureLine("unshallow "+pin+"\n") + "0000" + result},
		{"oversized shallow packet", shallow, "fff1" + result},
		{"oversized shallow list", fallback, oversized.String() + "0000" + result},
		{"raw pack", advertisement, "0008NAK\n" + string(pack)},
		{"server error", advertisement, "0008NAK\n" + holdoutFixtureLine("\x03secret diagnostic") + "0000"},
		{"unsupported delimiter", advertisement, result[:len(result)-4] + "0001"},
		{"missing flush", advertisement, result[:len(result)-4]},
		{"trailing payload", advertisement, result + "x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, roots := holdoutFixtureServer(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
					_, _ = io.WriteString(w, tc.advert)
					return
				}
				w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
				_, _ = io.WriteString(w, tc.response)
			})
			got, err := Fetch(t.Context(), server.URL, "", pin, roots, 1<<20, limits)
			if got != nil || !errors.Is(err, gitpack.ErrInvalid) || strings.Contains(err.Error(), "secret diagnostic") {
				t.Fatalf("got result=%t and %v, want fixed invalid artifact error", got != nil, err)
			}
		})
	}
}

func TestFetchHoldoutPackRejectsRedirect(t *testing.T) {
	pin, _, limits := holdoutFixturePack(t)
	for _, phase := range []string{http.MethodGet, http.MethodPost} {
		t.Run(phase, func(t *testing.T) {
			server, roots := holdoutFixtureServer(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/redirect-target" {
					t.Error("followed redirect")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if r.Method == phase {
					w.Header().Set("Location", "/redirect-target")
					w.WriteHeader(http.StatusTemporaryRedirect)
					return
				}
				w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
				_, _ = io.WriteString(w, holdoutFixtureAdvertisement(pin, "side-band-64k"))
			})
			got, err := Fetch(t.Context(), server.URL, "Bearer fixture-secret", pin, roots, 4096, limits)
			if got != nil || !errors.Is(err, errHoldoutFetchHTTP) {
				t.Fatalf("got result=%t and %v, want fixed response error", got != nil, err)
			}
		})
	}
}

func TestFetchHoldoutPackCancelsBodyRead(t *testing.T) {
	pin, _, limits := holdoutFixturePack(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	server, roots := holdoutFixtureServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
		w.(http.Flusher).Flush()
		cancel()
		<-r.Context().Done()
	})
	got, err := Fetch(ctx, server.URL, "", pin, roots, 4096, limits)
	if got != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("got result=%t and %v, want context cancellation", got != nil, err)
	}
}

func TestFetchHoldoutPackTipFallback(t *testing.T) {
	pin, pack, limits := holdoutFixturePack(t)
	head := strings.Repeat("1", 40)
	const tipCaps = "side-band-64k shallow allow-tip-sha1-in-want"
	advert := holdoutFixtureAdvertisement(head, tipCaps)
	refusal := holdoutFixtureLine("ERR upload-pack: not our ref " + pin)
	result := "00000008NAK\n" + holdoutFixtureLine("\x01"+string(pack)) + "0000"
	exact := int64(len(advert) + len(refusal) + len(result))
	for _, tc := range []struct {
		name, capabilities, firstResponse string
		budget                            int64
		cancelFirst                       bool
		posts                             int32
		want                              error
	}{
		{"shared budget exact", tipCaps, refusal, exact, false, 2, nil},
		{"refusal counts against budget", tipCaps, refusal, exact - 1, false, 2, errHoldoutFetchBytes},
		{"wrong refused SHA", tipCaps, holdoutFixtureLine("ERR upload-pack: not our ref " + head), exact, false, 1, errHoldoutFetchProtocol},
		{"truncated refusal", tipCaps, refusal[:len(refusal)-1], exact, false, 1, errHoldoutFetchProtocol},
		{"refusal with trailing data", tipCaps, refusal + "x", exact, false, 1, errHoldoutFetchProtocol},
		{"canceled response", tipCaps, "", exact, true, 1, context.Canceled},
		{"reachable capability", tipCaps + " allow-reachable-sha1-in-want", refusal, exact, false, 1, errHoldoutWantRefused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var posts atomic.Int32
			server, roots := holdoutFixtureServer(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
					_, _ = io.WriteString(w, holdoutFixtureAdvertisement(head, tc.capabilities))
					return
				}
				w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
				data, err := io.ReadAll(r.Body)
				step := posts.Add(1)
				want, depth, response := pin, "1", tc.firstResponse
				if step == 2 {
					want, depth, response = head, "32", result
				}
				expected := holdoutFixtureLine("want "+want+" side-band-64k shallow\n") +
					holdoutFixtureLine("deepen "+depth+"\n") + "00000009done\n"
				if err != nil || string(data) != expected {
					t.Errorf("unexpected upload-pack request %d: %q (%v)", step, data, err)
				}
				if tc.cancelFirst {
					w.(http.Flusher).Flush()
					cancel()
					<-r.Context().Done()
					return
				}
				_, _ = io.WriteString(w, response)
			})
			got, err := Fetch(ctx, server.URL, "", pin, roots, tc.budget, limits)
			if tc.want == nil {
				if err != nil || got == nil || !bytes.Equal(got.Pack, pack) {
					t.Fatalf("fetch did not return the fallback pack: %v", err)
				}
			} else if got != nil || !errors.Is(err, tc.want) {
				t.Fatalf("got result=%t and %v, want %v", got != nil, err, tc.want)
			}
			if count := posts.Load(); count != tc.posts {
				t.Errorf("upload-pack POSTs = %d, want %d", count, tc.posts)
			}
		})
	}
}
