package workersvc

import (
	"testing"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #5115: the job claim (plain and profile-bound isolated) and the isolated issue claim ship
// default_effort_builtin from the same resolution that produced default_effort. Run via
// ./e2e/run-store-it.sh.

type effortBuiltinCase struct {
	name, account string
	want          bool
	wantNone      bool
}

var effortBuiltinCases = []effortBuiltinCase{
	{name: "the owner has not chosen", want: true},
	{name: "an explicit account level", account: "high"},
	{name: "an explicit account level equal to the built-in", account: "medium"},
	{name: "the account Runtime default ships no level", account: "runtime", wantNone: true},
}

func requireClaimEffortBuiltin(t *testing.T, p *ClaimPayload, tc effortBuiltinCase) {
	t.Helper()
	if tc.wantNone != (p.Config.DefaultEffort == nil) {
		t.Fatalf("default_effort = %v, want none=%v", p.Config.DefaultEffort, tc.wantNone)
	}
	if p.Config.DefaultEffortBuiltin != tc.want {
		t.Errorf("DefaultEffortBuiltin = %v, want %v", p.Config.DefaultEffortBuiltin, tc.want)
	}
	requireBuiltinKey(t, tc.name, effortWireObject(t, p.Config), "default_effort_builtin", tc.want)
}

func TestJobClaimDefaultEffortBuiltinLiveDB(t *testing.T) {
	e := setupJobLiveDB(t, 0)
	for _, tc := range effortBuiltinCases {
		t.Run("plain job: "+tc.name, func(t *testing.T) {
			u := e.seedJobUser(t)
			e.ownJobsCleanup(t, u)
			e.makeTokenDefault(t, u)
			e.exec(`UPDATE users SET default_effort = $2 WHERE id = $1`, u, pgconv.TextOrNull(tc.account))
			v, err := e.svc.CreateJobRun(e.ctx, jobReq(cliCaller(u)))
			if err != nil {
				t.Fatalf("CreateJobRun: %v", err)
			}
			caps := []string{capability.RecoveryArchiveV1, jobCap, jobFilesCap}
			id := e.seedWorkerRow(t, u, false, nil, caps...)
			p, err := e.svc.Claim(e.ctx, store.Worker{ID: id, UserID: u, Name: "capable", Status: "online", ProtocolCapabilities: caps}, nil)
			if err != nil || p == nil || p.RunID != v.ID.String() {
				t.Fatalf("Claim = %+v, %v; want the job %s", p, err, v.ID)
			}
			if p.IsolatedFetch != nil {
				t.Fatalf("expected a plain job claim, got isolated: %+v", p.IsolatedFetch)
			}
			requireClaimEffortBuiltin(t, p, tc)
		})
		t.Run("isolated job: "+tc.name, func(t *testing.T) {
			u := e.seedJobUser(t)
			e.ownJobsCleanup(t, u)
			e.makeTokenDefault(t, u)
			e.exec(`UPDATE users SET default_effort = $2 WHERE id = $1`, u, pgconv.TextOrNull(tc.account))
			profID, name := e.seedProfile(t, "docs.example.com")
			prod, tok := e.seedProduct(t, u, []string{"research"})
			e.allow(t, prod, profID)
			v, err := e.svc.CreateJobRun(e.ctx, profileReq(productCaller(u, prod, tok), name))
			if err != nil {
				t.Fatalf("CreateJobRun: %v", err)
			}
			w := e.registeredLaneWorker(t, u, v.ID, laneProtocolCaps...)
			p, err := e.svc.Claim(e.ctx, w, nil)
			if err != nil || p == nil || p.RunID != v.ID.String() {
				t.Fatalf("Claim = %+v, %v; want the isolated job %s", p, err, v.ID)
			}
			if p.IsolatedFetch == nil {
				t.Fatal("expected an isolated claim")
			}
			requireClaimEffortBuiltin(t, p, tc)
		})
	}
}

func TestIsolatedIssueClaimDefaultEffortBuiltinLiveDB(t *testing.T) {
	for _, tc := range effortBuiltinCases {
		t.Run(tc.name, func(t *testing.T) {
			f := newIsoFix(t)
			f.env.exec(`UPDATE users SET default_effort = $2 WHERE id = $1`, f.userID, pgconv.TextOrNull(tc.account))
			run := f.queuedRun(t, 403, true)
			p := f.claimAs(t, f.laneWorker(t, run), run)
			if p.IsolatedFetch == nil {
				t.Fatal("expected an isolated claim")
			}
			requireClaimEffortBuiltin(t, p, tc)
		})
	}
}
