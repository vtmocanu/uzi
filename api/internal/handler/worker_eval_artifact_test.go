package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/evalartifact"
	"github.com/vtmocanu/uzi/api/internal/evalsvc"
	"github.com/vtmocanu/uzi/api/internal/jointoken"
	"github.com/vtmocanu/uzi/api/internal/store"
)

func evalArtifactRequest(runID uuid.UUID, body io.Reader) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/api/worker/runs/"+runID.String()+"/eval-artifact", body)
	r.Header.Set("Content-Type", "application/octet-stream")
	r.Header.Set("X-Eval-Claim-Generation", "1")
	r.Header.Set("X-Eval-Patch-Size", "2")
	r.Header.Set("X-Eval-Pack-Size", "3")
	for i, name := range []string{"Base", "Head", "Tree", "Neutral"} {
		r.Header.Set("X-Eval-"+name+"-Sha", strings.Repeat(strconv.Itoa(i+1), 40))
	}
	return r
}

func sizeOnlyEvalArtifact(r *http.Request) {
	for _, name := range []string{"Base", "Head", "Tree", "Neutral"} {
		r.Header.Del("X-Eval-" + name + "-Sha")
	}
	r.Header.Set("X-Eval-Outcome", "diff_too_large")
	r.Header.Set("X-Eval-Patch-Size", "9223372036854775807")
	r.Header.Set("X-Eval-Pack-Size", "9223372036854775807")
}

func TestDecodeEvalArtifactHeaders(t *testing.T) {
	for _, tc := range []struct {
		name, header, value string
		add                 bool
		want                error
	}{
		{"negative", "X-Eval-Patch-Size", "-1", false, evalsvc.ErrInvalidRequest},
		{"overflow", "X-Eval-Pack-Size", "9223372036854775808", false, evalsvc.ErrInvalidRequest},
		{"comma list", "X-Eval-Pack-Size", "3, 3", false, evalsvc.ErrInvalidRequest},
		{"duplicate", "X-Eval-Claim-Generation", "1", true, evalsvc.ErrInvalidRequest},
		{"zero generation", "X-Eval-Claim-Generation", "0", false, evalsvc.ErrInvalidRequest},
		{"missing sha", "X-Eval-Tree-Sha", "", false, evalsvc.ErrInvalidRequest},
		{"wrong type", "Content-Type", "application/json", false, evalsvc.ErrInvalidRequest},
		{"oversize declaration", "X-Eval-Pack-Size", "2097153", false, evalartifact.ErrTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := evalArtifactRequest(uuid.New(), nil)
			if tc.add {
				r.Header.Add(tc.header, tc.value)
			} else {
				r.Header.Set(tc.header, tc.value)
			}
			if _, err := decodeEvalArtifactHeaders(r.Header); !errors.Is(err, tc.want) {
				t.Fatalf("decode error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestDecodeEvalArtifactPublicationProof(t *testing.T) {
	for _, tc := range []struct {
		name   string
		values []string
		want   string
	}{
		{"absent", nil, ""},
		{"single", []string{"v1:proof"}, "v1:proof"},
		{"unrecognized", []string{"v2:proof"}, "v2:proof"},
		{"duplicate", []string{"v1:proof", "v1:proof"}, ""},
		{"over limit", []string{strings.Repeat("x", 125)}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := evalArtifactRequest(uuid.New(), strings.NewReader("abxyz"))
			for _, value := range tc.values {
				r.Header.Add("X-Eval-Publication-Scan", value)
			}
			req, err := decodeEvalArtifactHeaders(r.Header)
			if err != nil || req.PublicationScanProof != tc.want {
				t.Fatalf("proof = %q, %v, want %q", req.PublicationScanProof, err, tc.want)
			}
			if err := readEvalArtifactBody(httptest.NewRecorder(), r, &req); err != nil ||
				string(req.Patch) != "ab" || string(req.Pack) != "xyz" {
				t.Fatalf("proof affected body framing: %v", err)
			}
		})
	}
}

type evalArtifactWireDB struct {
	*evalRouteDB
	eligibility codeStatusRow
	checks      int
}

func (db *evalArtifactWireDB) QueryRow(ctx context.Context, query string, args ...any) pgx.Row {
	if strings.HasPrefix(query, "-- name: CheckEvalArtifactClaim ") {
		db.checks++
		if args[0] != db.run.ID || args[1] != db.worker.UserID || args[2] != db.worker.ID || args[3] != int64(1) {
			db.t.Fatalf("unexpected eligibility arguments %v", args)
		}
		return db.eligibility
	}
	return db.evalRouteDB.QueryRow(ctx, query, args...)
}

func TestEvalArtifactWorkerWire(t *testing.T) {
	const token = "eval-artifact-fixture"
	worker := store.Worker{ID: uuid.New(), UserID: uuid.New(), TokenHash: jointoken.Hash(token)}
	runID, receiptID := uuid.New(), uuid.New()
	for _, tc := range []struct {
		name, body string
		sizeOnly   bool
		maxFrame   bool
		contentLen int64
		gateErr    error
		ingestErr  error
		stale      bool
		busy       bool
		noAuth     bool
		want       int
	}{
		{name: "payload", body: "abxyz", contentLen: 5, want: http.StatusOK},
		{name: "size only", sizeOnly: true, want: http.StatusOK},
		{name: "chunked exact limit", maxFrame: true, contentLen: -1, want: http.StatusOK},
		{name: "chunked over limit", maxFrame: true, body: "!", contentLen: -1, want: http.StatusRequestEntityTooLarge},
		{name: "chunked short", body: "abxy", contentLen: -1, want: http.StatusBadRequest},
		{name: "chunked trailing", body: "abxyz!", contentLen: -1, want: http.StatusBadRequest},
		{name: "content length mismatch", contentLen: 4, want: http.StatusBadRequest},
		{name: "size only with trailing data", body: "!", sizeOnly: true, contentLen: -1, want: http.StatusBadRequest},
		{name: "foreign worker", gateErr: pgx.ErrNoRows, want: http.StatusNotFound},
		{name: "stale claim", stale: true, want: http.StatusConflict},
		{name: "saturated verifier", busy: true, want: http.StatusServiceUnavailable},
		{name: "no worker auth", noAuth: true, want: http.StatusUnauthorized},
		{name: "conflicting artifact", body: "abxyz", contentLen: 5, ingestErr: evalsvc.ErrArtifactConflict, want: http.StatusConflict},
		{name: "deadline", body: "abxyz", contentLen: 5, ingestErr: evalsvc.ErrTrialDeadline, want: http.StatusConflict},
		{name: "invalid artifact", body: "abxyz", contentLen: 5, ingestErr: evalartifact.ErrInvalid, want: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := &evalArtifactWireDB{
				evalRouteDB: &evalRouteDB{t: t, worker: worker, run: store.Run{ID: runID}},
				eligibility: codeStatusRow{value: struct{ Eligible bool }{!tc.stale}, err: tc.gateErr},
			}
			calls := 0
			h := &Handler{q: store.New(db), evalArtifact: &evalArtifactRoute{db: db, ingest: func(_ context.Context, gotWorker store.Worker, gotRun uuid.UUID, got evalsvc.ArtifactUpload) (evalsvc.ArtifactReceipt, error) {
				calls++
				if gotWorker.ID != worker.ID || gotRun != runID || got.ClaimGeneration != 1 {
					t.Fatal("ingest lost worker, run, or generation")
				}
				switch {
				case tc.sizeOnly:
					if got.Outcome != "diff_too_large" || got.PatchSize != 9223372036854775807 || got.PackSize != got.PatchSize || got.Patch != nil || got.Pack != nil {
						t.Fatal("ingest lost size-only metadata")
					}
				case tc.maxFrame:
					if len(got.Patch) != 2097152 || len(got.Pack) != 2097152 {
						t.Fatal("ingest lost max-sized payload")
					}
				default:
					if string(got.Patch) != "ab" || string(got.Pack) != "xyz" ||
						got.BaseSHA != strings.Repeat("1", 40) || got.HeadSHA != strings.Repeat("2", 40) ||
						got.TreeSHA != strings.Repeat("3", 40) || got.NeutralSHA != strings.Repeat("4", 40) {
						t.Fatal("ingest lost payload or SHA headers")
					}
				}
				return evalsvc.ArtifactReceipt{ID: receiptID}, tc.ingestErr
			}}}
			if tc.busy {
				for range cap(evalArtifactSlots) {
					evalArtifactSlots <- struct{}{}
				}
				defer func() {
					for range cap(evalArtifactSlots) {
						<-evalArtifactSlots
					}
				}()
			}
			content := tc.body
			if tc.maxFrame {
				content = strings.Repeat("a", 4194304) + content
			}
			var body io.Reader = strings.NewReader(content)
			if tc.noAuth || tc.stale || tc.gateErr != nil || tc.busy || tc.contentLen == 4 {
				body = evalUnreadPacket{t}
			}
			req := evalArtifactRequest(runID, body)
			req.ContentLength = tc.contentLen
			if tc.sizeOnly {
				sizeOnlyEvalArtifact(req)
			}
			if tc.maxFrame {
				req.Header.Set("X-Eval-Patch-Size", "2097152")
				req.Header.Set("X-Eval-Pack-Size", "2097152")
			}
			if !tc.noAuth {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			rec := httptest.NewRecorder()
			h.WorkerRoutes(nil).ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d, body = %s", rec.Code, tc.want, rec.Body.String())
			}
			if want := tc.want == http.StatusOK || tc.ingestErr != nil; (calls == 1) != want {
				t.Fatalf("ingest calls = %d, want one = %t", calls, want)
			}
			if want := !tc.noAuth; (db.checks == 1) != want {
				t.Fatalf("eligibility checks = %d, want one = %t", db.checks, want)
			}
			if rec.Code == http.StatusOK {
				var receipt evalsvc.ArtifactReceipt
				if err := json.Unmarshal(rec.Body.Bytes(), &receipt); err != nil || receipt.ID != receiptID {
					t.Fatalf("receipt = %s, decode error = %v", rec.Body.String(), err)
				}
			}
		})
	}
}
