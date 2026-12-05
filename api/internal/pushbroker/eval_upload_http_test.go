package pushbroker

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/vtmocanu/uzi/api/internal/evalartifact"
)

const evalUploadTestRef = "refs/heads/uzi/eval/3c1d7e52-9a4b-4f68-8d21-5e0b6a7c9d13/0123456789abcdef0123456789abcdef"

func writeEvalUploadAdvertisement(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
	_, _ = io.WriteString(w, refPacket("# service=git-upload-pack\n")+"0000"+
		refPacket(boundedLookupTip+" refs/heads/main\x00shallow\n")+"0000")
}

func TestPrepareEvalCreateUploadHTTPFailures(t *testing.T) {
	const remoteDetail = "fixture-private-response"
	for _, tc := range []struct {
		name       string
		exchange   int32 // Initial discovery, snapshot discovery, then snapshot POST.
		status     int
		retryAfter bool
		cause      error
	}{
		{name: "discovery bad gateway", exchange: 1, status: http.StatusBadGateway},
		{name: "discovery oversize bad gateway", exchange: 1, status: http.StatusBadGateway, cause: ErrRefAdvertisementTooLarge},
		{name: "discovery oversize advertisement", exchange: 1, status: http.StatusOK, cause: ErrRefAdvertisementTooLarge},
		{name: "discovery unavailable with truncated body", exchange: 1, status: http.StatusServiceUnavailable, cause: io.ErrUnexpectedEOF, retryAfter: true},
		{name: "snapshot discovery timeout with truncated body", exchange: 2, status: http.StatusGatewayTimeout, cause: io.ErrUnexpectedEOF},
		{name: "snapshot POST unavailable with truncated body", exchange: 3, status: http.StatusServiceUnavailable, cause: io.ErrUnexpectedEOF, retryAfter: true},
		{name: "snapshot POST timeout", exchange: 3, status: http.StatusGatewayTimeout},
		{name: "snapshot POST generic read failure", exchange: 3, status: http.StatusOK, cause: io.ErrUnexpectedEOF},
		{name: "discovery unauthorized", exchange: 1, status: http.StatusUnauthorized, cause: transport.ErrAuthenticationRequired},
		{name: "snapshot discovery missing", exchange: 2, status: http.StatusNotFound, cause: transport.ErrRepositoryNotFound},
		{name: "snapshot POST forbidden", exchange: 3, status: http.StatusForbidden, cause: transport.ErrAuthorizationFailed},
		{name: "rate limited with retry header", exchange: 1, status: http.StatusTooManyRequests, retryAfter: true},
		{name: "other server error", exchange: 3, status: http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := requests.Add(1)
				if r.Header.Get("Accept-Encoding") != "identity" {
					t.Errorf("exchange %d Accept-Encoding = %q", n, r.Header.Get("Accept-Encoding"))
				}
				method := http.MethodGet
				if n == 3 {
					method = http.MethodPost
				}
				if r.Method != method {
					t.Errorf("exchange %d method = %s, want %s", n, r.Method, method)
				}
				if n != tc.exchange {
					// A header on a successful exchange cannot taint a later failure.
					w.Header().Set("Retry-After", "90")
					w.Header().Set("Content-Encoding", "Identity")
					writeEvalUploadAdvertisement(w)
					return
				}
				if tc.retryAfter {
					w.Header()["rEtRy-AfTeR"] = []string{""}
				}
				if tc.cause == io.ErrUnexpectedEOF {
					w.Header().Set("Content-Length", "100")
				}
				w.WriteHeader(tc.status)
				if tc.cause == ErrRefAdvertisementTooLarge {
					_, _ = io.WriteString(w, strings.Repeat("x", MaxRefAdvertisementBytes+1))
					return
				}
				_, _ = io.WriteString(w, remoteDetail)
			}))
			defer server.Close()

			p, err := PrepareEvalCreate(t.Context(), EvalCreateOptions{
				CloneURL: server.URL + "/" + remoteDetail, Ref: evalUploadTestRef, TargetBranch: "main",
				BaseSHA: boundedLookupTip, TreeSHA: boundedLookupTip, NeutralSHA: boundedLookupTip,
			})
			if p != nil || err == nil || requests.Load() != tc.exchange {
				t.Fatalf("prepare = %v, %v after %d requests, want failure on exchange %d", p, err, requests.Load(), tc.exchange)
			}
			snapshot := tc.exchange > 1
			if errors.Is(err, ErrCIConfigGuard) != snapshot || errors.Is(err, ErrEvalSnapshotRead) != snapshot {
				t.Fatalf("prepare error = %v, want snapshot markers = %t", err, snapshot)
			}
			var unavailable *EvalUploadUnavailableError
			wantUnavailable := tc.status >= http.StatusBadGateway && tc.status <= http.StatusGatewayTimeout
			if errors.As(err, &unavailable) != wantUnavailable {
				t.Fatalf("prepare error = %v, want unavailable = %t", err, wantUnavailable)
			}
			if unavailable != nil {
				if unavailable.StatusCode != tc.status || unavailable.RetryAfter != tc.retryAfter {
					t.Fatalf("unavailable status = %d, RetryAfter = %t", unavailable.StatusCode, unavailable.RetryAfter)
				}
				if strings.Contains(fmt.Sprintf("%+v %#v", unavailable, errors.Unwrap(unavailable)), remoteDetail) {
					t.Fatal("typed error or its cause exposed a remote detail")
				}
			}
			if tc.cause != nil && !errors.Is(err, tc.cause) {
				t.Fatalf("prepare error = %v, want cause %v", err, tc.cause)
			}
			if strings.Contains(fmt.Sprintf("%+v %#v", err, err), remoteDetail) {
				t.Fatal("prepare error exposed a remote detail")
			}
		})
	}
}

func TestPrepareEvalCreatePermanentInputs(t *testing.T) {
	for _, tc := range []struct {
		name     string
		change   func(*EvalCreateOptions)
		want     error
		requests int32
	}{
		{"invalid ref", func(o *EvalCreateOptions) { o.Ref = "refs/heads/main" }, ErrInvalidRef, 0},
		{"oversize patch", func(o *EvalCreateOptions) { o.Patch = make([]byte, evalartifact.MaxPatchBytes+1) }, evalartifact.ErrTooLarge, 0},
		{"missing target", func(o *EvalCreateOptions) { o.TargetBranch = "missing" }, ErrCIConfigGuard, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				writeEvalUploadAdvertisement(w)
			}))
			defer server.Close()
			o := EvalCreateOptions{
				CloneURL: server.URL + "/repo", Ref: evalUploadTestRef, TargetBranch: "main",
				BaseSHA: boundedLookupTip, TreeSHA: boundedLookupTip, NeutralSHA: boundedLookupTip,
			}
			tc.change(&o)
			p, err := PrepareEvalCreate(t.Context(), o)
			var unavailable *EvalUploadUnavailableError
			if p != nil || !errors.Is(err, tc.want) || errors.Is(err, ErrEvalSnapshotRead) ||
				errors.As(err, &unavailable) || requests.Load() != tc.requests {
				t.Fatalf("prepare = %v, %v after %d requests, want %v after %d requests", p, err, requests.Load(), tc.want, tc.requests)
			}
		})
	}
}

type evalEncodingFixtureTransport struct {
	*advertisementFixtureTransport
	encoding     string
	uncompressed bool
}

func (f evalEncodingFixtureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := f.advertisementFixtureTransport.RoundTrip(req)
	if f.encoding != "" {
		resp.Header["content-encoding"] = []string{"identity", f.encoding}
	}
	resp.Uncompressed = f.uncompressed
	return resp, err
}

func TestPrepareEvalCreateRejectsEncodedUploadBeforeReading(t *testing.T) {
	for _, tc := range []struct {
		name         string
		encoding     string
		uncompressed bool
	}{
		{name: "non-identity encoding after identity", encoding: "gzip"},
		{name: "already decompressed", uncompressed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &advertisementFixtureTransport{body: []byte("fixture upload response"), length: -1}
			previous := brokerHTTPClient.Transport
			brokerHTTPClient.Transport = evalEncodingFixtureTransport{body, tc.encoding, tc.uncompressed}
			defer func() { brokerHTTPClient.Transport = previous }()

			p, err := PrepareEvalCreate(t.Context(), EvalCreateOptions{
				CloneURL: "http://example.com/repo", Ref: evalUploadTestRef, TargetBranch: "main",
				BaseSHA: boundedLookupTip, TreeSHA: boundedLookupTip, NeutralSHA: boundedLookupTip,
			})
			if p != nil || err == nil || body.read != 0 || !body.closed {
				t.Fatalf("prepare = %v, %v, body read = %d closed = %t", p, err, body.read, body.closed)
			}
		})
	}
}

func TestReadEvalTipDoesNotObservePreparationFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept-Encoding") == "identity" {
			t.Error("readback used preparation encoding policy")
		}
		w.Header().Set("Retry-After", "")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	tip, present, err := ReadEvalTip(t.Context(), ListRefsOptions{CloneURL: server.URL + "/repo"}, evalUploadTestRef)
	var unavailable *EvalUploadUnavailableError
	if tip != "" || present || err == nil || errors.As(err, &unavailable) {
		t.Fatalf("readback = %q, %t, %v, want ordinary discovery failure", tip, present, err)
	}
}
