package handler

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/jointoken"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// Every existing worker route has an explicit classification. The three mixed
// archive/chat routes enforce their payload or row checks inside the handler.
func TestEvalTrialWorkerRouteTable(t *testing.T) {
	h := &Handler{}
	expected := map[string]uintptr{}
	for _, group := range []struct {
		guard  func(http.Handler) http.Handler
		routes string
	}{
		{nil, `
POST /register
POST /heartbeat
POST /hibernation/inventory
POST /hibernation/exclusion-final
POST /runs/claim
POST /runs/{id}/messages
POST /runs/{id}/usage
POST /runs/{id}/state
POST /runs/{id}/credential-switch/apply
POST /runs/{id}/credential-switch/codex/preflight
POST /runs/{id}/policy-hold
POST /runs/{id}/policy-recovery-verified
POST /runs/{id}/forge-clone-success
POST /runs/{id}/semantic/candidate
GET /runs/{id}/semantic/coverage
POST /runs/{id}/semantic/coverage/reserve
POST /runs/{id}/semantic/coverage/settle
POST /runs/{id}/semantic/coverage/publish
POST /runs/{id}/cross-checks
GET /runs/{id}/cross-checks/code/latest
POST /runs/{id}/cross-checks/code/dispositions
GET /runs/{id}/cross-checks/plan/latest
GET /runs/{id}/cross-checks/plan/{round}
POST /runs/{id}/cross-check-verdict
GET /runs/{id}/inputs
GET /runs/{id}/eval-wall
POST /runs/{id}/eval-wall
POST /runs/{id}/inputs/ack
POST /runs/{id}/inputs/applied
POST /runs/{id}/inputs/included
POST /runs/{id}/inputs/discarded
GET /runs/{id}/follow-ups
POST /runs/{id}/completion/permit
POST /runs/{id}/completion/attempt
POST /runs/{id}/completion/hold
POST /runs/{id}/wall-park
POST /runs/{id}/iteration-park
POST /runs/{id}/pause
POST /runs/{id}/base-attestation-hold
POST /runs/{id}/phase-switch-hold
POST /runs/{id}/repo-agent-source-hold
GET /runs/{id}/ownership
GET /runs/{id}/message-gaps
GET /runs/{id}/orphan-classification
GET /runs/{id}/run-env-redact
POST /runs/{id}/lead-config
POST /runs/{id}/codex-catalog-default
GET /runs/{id}/interrupted-calls
POST /runs/{id}/codex/release
POST /runs/{id}/codex/refresh
POST /runs/{id}/codex/admission-signal
POST /runs/{id}/codex/operation-admission
POST /runs/{id}/job-result
POST /runs/{id}/eval-artifact
GET /runs/{id}/eval-grade-input
POST /runs/{id}/eval-grade-result
GET /runs/{id}/files/{fileID}
POST /runs/{id}/files
GET /chat/runs
POST /runs/{id}/proposals
POST /runs/{id}/findings
POST /runs/{id}/summary/intent
POST /runs/{id}/summary/plan
POST /terminal-rejections
GET /runs/{id}/terminal-rejection-custody
POST /runs/{id}/archives/reserve
POST /runs/{id}/archives/release
POST /runs/{id}/archives/{captureID}/reconcile
POST /runs/{id}/archives/{captureID}/upload
GET /runs/{id}/archives/{captureID}
GET /runs/{id}/fresh-resume/{frid}/bundle
POST /runs/{id}/fresh-resume/{frid}/abandon
POST /runs/{id}/fresh-resume/{frid}/seeded
GET /runs/{id}/fresh-resume/{frid}/state
GET /runs/{id}/recovery-holds
`},
		{h.refuseEvalTrialRuns, `
POST /runs/{id}/publication-intent
POST /runs/{id}/memory/reserve
POST /runs/{id}/memory/outcome
POST /runs/{id}/memory/settlement
POST /runs/{id}/semantic/observation
POST /runs/{id}/publish
POST /runs/{id}/publication-context
POST /runs/{id}/memory
GET /runs/{id}/memory
POST /runs/{id}/decisions-memo
GET /runs/{id}/decisions-memo
GET /runs/{id}/forge/issues/{iid}
GET /runs/{id}/forge/issues
GET /runs/{id}/forge/issues/{iid}/label-events
GET /runs/{id}/forge/merge-requests/{iid}
GET /runs/{id}/forge/pipelines/{pipeline_id}/jobs
GET /runs/{id}/forge/latest-pipeline
POST /runs/{id}/forge/mr-threads/reply
POST /runs/{id}/forge/mr-threads/resolve
POST /runs/{id}/pr-description/stage
POST /runs/{id}/pr-description/bind
POST /runs/{id}/pr-description/lookup
POST /runs/{id}/pr-description/ack
POST /runs/{id}/recovery-holds/{holdID}/settle
POST /runs/{id}/recovery-holds/{holdID}/settle-live
`},
		{h.refuseEvalTrialHeldPublication, `
POST /runs/{id}/held-publication
`},
		{h.refuseEvalTrialTerminalPreservation, `
POST /runs/{id}/terminal-preservation
`},
		{h.refuseEvalTrialTargets, `
GET /runs/{id}/trace
POST /runs/{id}/review
POST /runs/{id}/task-review
GET /chat/runs/{id}
GET /chat/runs/{id}/messages
`},
		{h.refuseEvalTrialArchiveRedundancy, `
POST /runs/{id}/archives/{captureID}/redundancy
`},
	} {
		for _, route := range strings.Split(strings.TrimSpace(group.routes), "\n") {
			if _, ok := expected[route]; ok {
				t.Fatalf("duplicate classification for %s", route)
			}
			expected[route] = reflect.ValueOf(group.guard).Pointer()
		}
	}
	limiters := newProbeLimiters()
	for name, router := range map[string]http.Handler{
		"main":   h.Routes(limiters[0], limiters[1], limiters[2], limiters[3], limiters[4], limiters[5], limiters[6], limiters[7], limiters[8], limiters[9], limiters[10]),
		"worker": h.WorkerRoutes(limiters[4]),
	} {
		t.Run(name, func(t *testing.T) {
			seen := map[string]bool{}
			err := chi.Walk(router.(chi.Routes), func(method, pattern string, _ http.Handler, mws ...func(http.Handler) http.Handler) error {
				route, ok := strings.CutPrefix(pattern, "/api/worker/")
				if !ok {
					return nil
				}
				key := method + " /" + route
				want, classified := expected[key]
				if !classified {
					return fmt.Errorf("unclassified route %s", key)
				}
				seen[key] = true
				authAt, evalAt := -1, -1
				var got uintptr
				for i, middleware := range mws {
					if classifyAuthMW(middleware) == kindWorker {
						authAt = i
					}
					ptr := reflect.ValueOf(middleware).Pointer()
					switch ptr {
					case reflect.ValueOf(h.refuseEvalTrialRuns).Pointer(), reflect.ValueOf(h.refuseEvalTrialTargets).Pointer(),
						reflect.ValueOf(h.refuseEvalTrialHeldPublication).Pointer(), reflect.ValueOf(h.refuseEvalTrialTerminalPreservation).Pointer(),
						reflect.ValueOf(h.refuseEvalTrialArchiveRedundancy).Pointer():
						got, evalAt = ptr, i
					}
				}
				if got != want || (evalAt >= 0 && (authAt < 0 || authAt >= evalAt)) {
					t.Errorf("%s: incorrect eval guard or middleware order", key)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			for key := range expected {
				if !seen[key] {
					t.Errorf("missing route %s", key)
				}
			}
		})
	}
}

type evalRouteDB struct {
	store.DBTX
	t       *testing.T
	worker  store.Worker
	run     store.Run
	custody bool
	capture store.RecoveryCapture
}

func (db *evalRouteDB) QueryRow(_ context.Context, query string, args ...any) pgx.Row {
	var value any
	switch strings.Fields(query)[2] {
	case "GetWorkerByTokenHash":
		value = db.worker
	case "GetRunByID":
		if args[0] == db.run.ID {
			value = db.run
		}
	case "GetRunByIDForUser":
		if args[0] == db.run.ID && args[1] == db.run.UserID {
			value = db.run
		}
	case "GetRunOwnedByWorker":
		if args[0] == db.run.ID && args[1] == db.run.WorkerID {
			value = db.run
		}
	case "GetHeldPublicationHold":
		if db.custody && args[0] == db.run.ID && args[1] == db.run.UserID && args[2] == db.worker.ID && args[3] == int64(7) {
			value = store.RecoveryCustodyHold{}
		}
	case "HasOpenGuardedHoldForWorker":
		value = struct{ Exists bool }{db.custody && args[0] == db.run.ID && args[1] == db.run.UserID && args[2] == db.worker.ID}
	case "GetCaptureForOwner":
		if args[0] == db.capture.ID && args[1] == db.run.ID && args[2] == db.run.UserID {
			value = db.capture
		}
	default:
		db.t.Fatalf("unexpected database query %s", strings.Fields(query)[2])
	}
	if value == nil {
		return codeStatusRow{err: pgx.ErrNoRows}
	}
	return codeStatusRow{value: value}
}

// A refused packet must never reach a handler that reads an upload body.
type evalUnreadPacket struct{ t *testing.T }

func (p evalUnreadPacket) Read([]byte) (int, error) {
	p.t.Fatal("refused packet body was read")
	return 0, nil
}

func TestEvalTrialWorkerRefusals(t *testing.T) {
	for _, name := range []string{
		"legacy publish", "V1 held", "V2 held after reassignment",
		"terminal after reassignment", "terminal without custody after reassignment",
		"archive redundancy after reassignment", "thin upload after reassignment", "full upload after reassignment",
		"held release after reassignment", "thin release after reassignment", "full release after reassignment",
		"legacy chat messages after reassignment", "foreign owner", "non-eval",
	} {
		t.Run(name, func(t *testing.T) {
			const token = "eval-route-fixture" //nolint:gosec // G101: inert worker route test fixture.
			worker := store.Worker{ID: uuid.New(), UserID: uuid.New(), TokenHash: jointoken.Hash(token)}
			db := &evalRouteDB{t: t, worker: worker, run: store.Run{ID: uuid.New(), UserID: worker.UserID, WorkerID: pgconv.UUID(worker.ID), Kind: "eval_trial"}}
			method, routePrefix := http.MethodPost, "/api/worker/runs/"
			var suffix string
			var body io.Reader = evalUnreadPacket{t}
			manifest := `{"prerequisite_shas":["aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"]}`
			want := http.StatusForbidden
			switch name {
			case "legacy publish":
				suffix = "publish"
			case "V1 held":
				suffix = "held-publication"
			case "V2 held after reassignment":
				suffix = "held-publication"
				db.worker.ProtocolCapabilities = []string{capability.RecoveryHeldPublicationV2}
				db.custody = true
			case "terminal after reassignment":
				suffix = "terminal-preservation"
				db.custody = true
			case "archive redundancy after reassignment", "thin upload after reassignment", "full upload after reassignment":
				db.capture = store.RecoveryCapture{ID: uuid.New(), OriginalWorkerID: pgconv.UUID(worker.ID)}
				suffix = "archives/" + db.capture.ID.String() + "/redundancy"
				if name != "archive redundancy after reassignment" {
					suffix = "archives/" + db.capture.ID.String() + "/upload"
				}
				if name == "full upload after reassignment" {
					// A missing checksum reaches ordinary archive validation.
					manifest = `{}`
					want = http.StatusBadRequest
				}
			case "held release after reassignment":
				suffix = "archives/release"
				db.custody = true
				body = strings.NewReader(`{"generation":7,"final_disposition":{"kind":"held_publication"}}`)
			case "thin release after reassignment", "full release after reassignment":
				suffix = "archives/release"
				db.capture = store.RecoveryCapture{ID: uuid.New(), OriginalWorkerID: pgconv.UUID(worker.ID)}
				if name == "thin release after reassignment" {
					db.capture.PrerequisiteShas = []string{strings.Repeat("a", 40)}
				} else {
					// A missing coverage digest reaches ordinary archive validation.
					want = http.StatusBadRequest
				}
				body = strings.NewReader(fmt.Sprintf(`{"generation":7,"final_disposition":{"kind":"archive","capture_id":%q}}`, db.capture.ID.String()))
			case "legacy chat messages after reassignment":
				method, routePrefix = http.MethodGet, "/api/worker/chat/runs/"
				suffix = "messages"
			case "foreign owner", "terminal without custody after reassignment":
				suffix = "terminal-preservation"
				if name == "foreign owner" {
					db.run.UserID = uuid.New()
				}
				want = http.StatusUnprocessableEntity
			case "non-eval":
				suffix = "publish"
				db.run.Kind = "issue"
				want = http.StatusBadRequest
			}
			if strings.HasSuffix(name, "after reassignment") || name == "foreign owner" {
				db.run.WorkerID = pgconv.UUID(uuid.New())
			}
			q := store.New(db)
			box := newHandlerTestBox(t)
			h := &Handler{q: q, box: box, wsvc: workersvc.New(q, box, workersvc.Params{})}
			req := httptest.NewRequest(method, routePrefix+db.run.ID.String()+"/"+suffix, body)
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("X-Uzi-Held-Generation", "7")
			req.Header.Set(recoveryManifestHeader, manifest)
			rec := httptest.NewRecorder()
			h.WorkerRoutes(newProbeLimiters()[4]).ServeHTTP(rec, req)
			if rec.Code != want || (want == http.StatusForbidden && !strings.Contains(rec.Body.String(), `"eval_forge_write_refused"`)) {
				t.Fatalf("got %d %s, want %d", rec.Code, rec.Body.String(), want)
			}
		})
	}
}
