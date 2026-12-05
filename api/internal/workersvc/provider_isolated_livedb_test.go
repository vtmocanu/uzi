package workersvc

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// provider_isolated_livedb_test.go is PRD #4322 M3's server side against a real Postgres: a job that names
// a site list under a selected provider source runs on the isolated lane, so it is admitted at create only
// for an operator-listed isolated provider host on port 443 (source, profile, host, cap, model, in that
// order, atomically), re-checked at every claim (assembly before any ciphertext read, and the final locked
// recheck), claimed only by a lane worker advertising claude_provider_isolated_v1, and delivered with its
// provider binding kept. Every owner is also seeded with a USABLE default vendor token, so an unintended
// vendor fallback would succeed and fail the test. Skipped unless UZI_TEST_DATABASE_URL points at a
// throwaway Postgres; run via ./e2e/run-store-it.sh. Every test name ends LiveDB so the store-IT sweep
// selects it.

// pisoFix is a provider-sourced owner (see pjobFix) with the isolated lane enabled, the fixture's gateway
// host (pisoLaneHost) listed as an isolated provider host, and a site list ("profile") the jobs name.
type pisoFix struct {
	*pjobFix
	profileID uuid.UUID
	profile   string
}

func newPIsoFixMap(t *testing.T, modelMap string) *pisoFix {
	t.Helper()
	p := newPJobFixMap(t, modelMap)
	p.svc.SetIsolatedLaneEnabled(true)
	p.svc.p.IsolatedProviderHosts = []string{pisoLaneHost}
	id, name := p.je.seedProfile(t, "docs.example.com")
	return &pisoFix{pjobFix: p, profileID: id, profile: name}
}

func newPIsoFix(t *testing.T) *pisoFix { return newPIsoFixMap(t, pvDefaultMap) }

func (p *pisoFix) createSite() (JobView, error) {
	return p.svc.CreateJobRun(p.env.ctx, profileReq(cliCaller(p.userID), p.profile))
}

func (p *pisoFix) mustCreateSite() store.Run {
	p.t.Helper()
	v, err := p.createSite()
	if err != nil {
		p.t.Fatalf("CreateJobRun (site list): %v", err)
	}
	return mustRun(p.t, p.env, v.ID)
}

// laneWorker is the run-bound ephemeral lane worker the provisioner would create for run, registered with
// caps (every capability a fully capable M3 lane worker advertises when none is given).
func (p *pisoFix) laneWorker(run store.Run, caps ...string) store.Worker {
	p.t.Helper()
	if len(caps) == 0 {
		caps = pisoFullCaps
	}
	return p.je.registeredLaneWorker(p.t, p.userID, run.ID, caps...)
}

// siteInput attaches a stored input file and a text input to a site-list create.
func (p *pisoFix) siteInput(caller JobCaller) (CreateJobParams, store.JobFile) {
	p.t.Helper()
	jf := NewJobFiles(p.env.pool, p.env.box, wide(), nil)
	p.svc.SetJobFiles(jf)
	f := p.putUnattachedInput(jf, "attached input")
	req := profileReq(caller, p.profile)
	req.Inputs = []JobInput{{Name: "notes.md", Content: "alpha"}}
	req.InputFileIDs = []uuid.UUID{f.ID}
	return req, f
}

// createdRows reads, through a separate connection, what a create committed for the owner: the job runs,
// their inputs and origins, and the run the stored input file is attached to.
func (p *pisoFix) createdRows(fileID uuid.UUID) (runs, inputs, origins int, attachedTo pgtype.UUID) {
	p.t.Helper()
	err := p.aux.QueryRow(p.env.ctx, `SELECT
		(SELECT count(*) FROM runs WHERE user_id = $1 AND kind = 'job'),
		(SELECT count(*) FROM job_inputs ji JOIN runs r ON r.id = ji.run_id WHERE r.user_id = $1),
		(SELECT count(*) FROM job_origins jo JOIN runs r ON r.id = jo.run_id WHERE r.user_id = $1),
		(SELECT run_id FROM job_files WHERE id = $2)`, p.userID, fileID).Scan(&runs, &inputs, &origins, &attachedTo)
	if err != nil {
		p.t.Fatalf("read the create's rows: %v", err)
	}
	return
}

// wantRolledBack asserts a refused create left no run, input or origin and put the stored input file back
// to unattached.
func (p *pisoFix) wantRolledBack(fileID uuid.UUID) {
	p.t.Helper()
	if runs, inputs, origins, attached := p.createdRows(fileID); runs != 0 || inputs != 0 || origins != 0 || attached.Valid {
		p.t.Fatalf("a refused create left runs=%d inputs=%d origins=%d, input file attached to %v; want 0/0/0 and unattached", runs, inputs, origins, attached)
	}
}

// tryLaneClaim is ClaimRun as Service.Claim parameterizes it for a run-bound lane worker: the worker's lane
// marker and ephemeral binding come from its ROW (the provisioner's), and its stored protocol capabilities
// are what the claim clauses read.
func (p *pisoFix) tryLaneClaim(w store.Worker) (store.Run, error) {
	p.t.Helper()
	params := p.je.claimParams(p.userID, w.ID, false, w.ProtocolCapabilities, false)
	params.WorkerIsolatedLane = w.IsolatedLane
	params.IsEphemeral = w.Ephemeral
	params.EphemeralRunID = w.EphemeralRunID
	return p.env.q.ClaimRun(p.env.ctx, params)
}

// fetchCredentialRows counts the fetch credential rows of a run.
func (p *pisoFix) fetchCredentialRows(runID uuid.UUID) int {
	p.t.Helper()
	var n int
	if err := p.aux.QueryRow(p.env.ctx, `SELECT count(*) FROM run_fetch_credentials WHERE run_id = $1`, runID).Scan(&n); err != nil {
		p.t.Fatalf("count fetch credentials: %v", err)
	}
	return n
}

// snapshotNull reports whether runs.egress_snapshot of the run is NULL.
func (p *pisoFix) snapshotNull(runID uuid.UUID) bool {
	p.t.Helper()
	var null bool
	if err := p.aux.QueryRow(p.env.ctx, `SELECT egress_snapshot IS NULL FROM runs WHERE id = $1`, runID).Scan(&null); err != nil {
		p.t.Fatalf("read egress_snapshot: %v", err)
	}
	return null
}

// wantAssemblyRefusal asserts the claim ended before the fetch credential was minted: a failed run and no
// credential row and no snapshot (a refusal at (c) or (d) would leave both).
func (p *pisoFix) wantAssemblyRefusal(runID uuid.UUID) {
	p.t.Helper()
	if n := p.fetchCredentialRows(runID); n != 0 {
		p.t.Fatalf("run_fetch_credentials rows = %d, want 0: an assembly refusal returns before the fetch credential is minted", n)
	}
	if !p.snapshotNull(runID) {
		p.t.Fatal("runs.egress_snapshot is set: an assembly refusal returns before the site list is snapshotted")
	}
}

// claimRefusedAs claims run on a fresh fully capable lane worker and asserts nothing was delivered and the
// run failed terminally with want and none of the lower-precedence reasons in notWant.
func (p *pisoFix) claimRefusedAs(run store.Run, want string, notWant ...string) store.Run {
	p.t.Helper()
	payload, err := p.claim(p.laneWorker(run))
	if err != nil || payload != nil {
		p.t.Fatalf("Claim = (%v, %v), want nothing delivered", payload != nil, err)
	}
	got := p.wantFailedTerminally(run.ID, want)
	for _, other := range notWant {
		if strings.Contains(got.FailureReason.String, other) {
			p.t.Fatalf("failure_reason %q names %s: a higher-precedence refusal must decide alone", got.FailureReason.String, other)
		}
	}
	return got
}

// cloneService is a second Service over the same database with its own isolated provider-host list: the
// api after a restart with a different UZI_ISOLATED_PROVIDER_HOSTS.
func (p *pisoFix) cloneService(hosts ...string) *Service {
	p.t.Helper()
	s := New(p.env.q, p.env.box, p.svc.p)
	s.SetVault(p.env.vlt)
	s.txBeginner = p.env.pool
	s.SetIsolatedLaneEnabled(true)
	s.p.IsolatedProviderHosts = hosts
	return s
}

// ---------------------------------------------------------------------------------------------
// Create: admission, atomicity, precedence.
// ---------------------------------------------------------------------------------------------

// TestProviderSiteListJobCreateLiveDB: a site-list job under a selected provider source is admitted for a
// listed host on 443 and frozen on all five binding columns and its egress profile; every single fault
// (unusable source, unknown profile, a product's disallowed profile, unlisted host, a non-443 port, an
// unmapped model) is its own typed
// refusal and commits NOTHING: no run, no input, no origin, and the stored input file the create was about
// to attach is back to unattached. The vendor site-list job is unchanged.
//
// MUTATION CHECK: deleting the closure's isolatedProviderHostAdmitted check in CreateJobRun makes the
// unlisted-host and port subtests red (the job commits).
func TestProviderSiteListJobCreateLiveDB(t *testing.T) {
	t.Run("a listed host on 443 is admitted and frozen with its egress profile and input", func(t *testing.T) {
		p := newPIsoFix(t)
		req, f := p.siteInput(cliCaller(p.userID))
		v, err := p.svc.CreateJobRun(p.env.ctx, req)
		if err != nil {
			t.Fatalf("CreateJobRun: %v", err)
		}
		r := mustRun(t, p.env, v.ID)
		p.wantProviderJob(r, p.provider, p.key)
		if r.ModelProviderKeyRev.Int64 != p.keyRev() || r.ModelProviderRevision.Int32 != 1 || r.ModelProviderKeyMode.String != "user_key" {
			t.Fatalf("binding = %+v, want all five columns frozen (key rev %d)", bindingOfRun(r), p.keyRev())
		}
		if !r.EgressProfileID.Valid || uuid.UUID(r.EgressProfileID.Bytes) != p.profileID {
			t.Fatalf("egress_profile_id = %v, want %s", r.EgressProfileID, p.profileID)
		}
		if runs, inputs, origins, attached := p.createdRows(f.ID); runs != 1 || inputs != 1 || origins != 1 || !attached.Valid || uuid.UUID(attached.Bytes) != v.ID {
			t.Fatalf("committed runs=%d inputs=%d origins=%d, input file attached to %v; want 1/1/1 attached to %s", runs, inputs, origins, attached, v.ID)
		}
		p.wantNoVendor(v.ID)
	})

	faults := []struct {
		name  string
		setup func(p *pisoFix, req *CreateJobParams)
		want  func(err error) bool
	}{
		{"unusable source", func(p *pisoFix, _ *CreateJobParams) {
			p.env.exec(`UPDATE model_providers SET retired_at = now() WHERE id = $1`, p.provider)
		}, func(err error) bool { return isUnusable(err, SourceUnusableRetired) }},
		{"unknown profile", func(_ *pisoFix, req *CreateJobParams) { req.EgressProfile = "no-such-list" },
			func(err error) bool { return errors.Is(err, ErrJobProfileNotFound) }},
		{"unlisted host", func(p *pisoFix, _ *CreateJobParams) { p.svc.p.IsolatedProviderHosts = []string{pisoOther} },
			func(err error) bool { return errors.Is(err, ErrProviderHostNotAdmittedIsolated) }},
		{"an empty host list", func(p *pisoFix, _ *CreateJobParams) { p.svc.p.IsolatedProviderHosts = nil },
			func(err error) bool { return errors.Is(err, ErrProviderHostNotAdmittedIsolated) }},
		{"a listed host on port 8443", func(p *pisoFix, _ *CreateJobParams) {
			const url = "https://gw.example.com:8443/anthropic"
			p.svc.p.ProviderAllowedBaseURLs = []string{url}
			p.editRevision(url)
		}, func(err error) bool { return errors.Is(err, ErrProviderHostNotAdmittedIsolated) }},
	}
	for _, tc := range faults {
		t.Run(tc.name+": typed refusal, nothing committed, input unattached", func(t *testing.T) {
			p := newPIsoFix(t)
			req, f := p.siteInput(cliCaller(p.userID))
			tc.setup(p, &req)
			_, err := p.svc.CreateJobRun(p.env.ctx, req)
			if !tc.want(err) {
				t.Fatalf("err = %v, want the %s refusal", err, tc.name)
			}
			p.wantRolledBack(f.ID)
		})
	}
	t.Run("a product token naming a profile its product is not allowed (host listed): 403, nothing committed, input unattached", func(t *testing.T) {
		// pisoLaneHost is listed (newPIsoFix), so the product's disallowed profile is the only fault.
		p := newPIsoFix(t)
		prod, tok := p.je.seedProduct(t, p.userID, []string{"research"}) // allowed no site list
		req, f := p.siteInput(productCaller(p.userID, prod, tok))
		_, err := p.svc.CreateJobRun(p.env.ctx, req)
		if !errors.Is(err, ErrJobProfileNotAllowed) { // the handler maps it to 403 egress_profile_not_allowed
			t.Fatalf("err = %v, want ErrJobProfileNotAllowed", err)
		}
		p.wantRolledBack(f.ID)
	})
	t.Run("an unmapped model: typed refusal, nothing committed, input unattached", func(t *testing.T) {
		p := newPIsoFixMap(t, pvJobNoSonnetMap)
		req, f := p.siteInput(cliCaller(p.userID))
		_, err := p.svc.CreateJobRun(p.env.ctx, req)
		var um *ProviderModelUnmappedError
		if !errors.Is(err, ErrProviderModelUnmapped) || !errors.As(err, &um) || um.Source != "job" || um.Model != "sonnet" {
			t.Fatalf("err = %v, want ProviderModelUnmappedError{sonnet, job}", err)
		}
		p.wantRolledBack(f.ID)
	})
	t.Run("an unmapped model after the host is judged: the host is admitted, the model refused post-insert", func(t *testing.T) {
		p := newPIsoFixMap(t, pvJobNoSonnetMap)
		inserted := p.countRunInserts(t)
		_, err := p.createSite()
		if !errors.Is(err, ErrProviderModelUnmapped) {
			t.Fatalf("err = %v, want provider_model_unmapped", err)
		}
		// The refusal is post-insert: the run INSERT ran and was rolled back with its input.
		if n := inserted(); n != 1 {
			t.Fatalf("run INSERT statements = %d, want 1 (insert ran, then rolled back)", n)
		}
	})
	t.Run("a vendor site-list job is unchanged: no source, no host list", func(t *testing.T) {
		p := newPIsoFix(t)
		p.svc.p.IsolatedProviderHosts = nil
		p.env.exec(`UPDATE users SET claude_provider_id = NULL, claude_provider_scope_id = NULL WHERE id = $1`, p.userID)
		r := p.mustCreateSite()
		p.wantVendorJob(r)
		if !r.EgressProfileID.Valid || uuid.UUID(r.EgressProfileID.Bytes) != p.profileID {
			t.Fatalf("egress_profile_id = %v, want %s", r.EgressProfileID, p.profileID)
		}
	})
}

// TestProviderSiteListJobCreatePrecedenceLiveDB pins the order of refusals pairwise: source, then profile
// (404, product 403), then host, then the active-job cap, then model. Each pair carries BOTH faults and
// asserts the earlier rung alone, leaving nothing committed.
func TestProviderSiteListJobCreatePrecedenceLiveDB(t *testing.T) {
	t.Run("source + profile: the source speaks, revealing nothing about the profile", func(t *testing.T) {
		p := newPIsoFix(t)
		req, f := p.siteInput(cliCaller(p.userID))
		req.EgressProfile = "no-such-list"
		p.env.exec(`UPDATE model_providers SET retired_at = now() WHERE id = $1`, p.provider)
		if _, err := p.svc.CreateJobRun(p.env.ctx, req); !isUnusable(err, SourceUnusableRetired) {
			t.Fatalf("err = %v, want provider_source_unusable (retired)", err)
		}
		p.wantRolledBack(f.ID)
	})
	t.Run("profile + host: the unknown profile is a 404", func(t *testing.T) {
		p := newPIsoFix(t)
		req, f := p.siteInput(cliCaller(p.userID))
		req.EgressProfile = "no-such-list"
		p.svc.p.IsolatedProviderHosts = []string{pisoOther}
		if _, err := p.svc.CreateJobRun(p.env.ctx, req); !errors.Is(err, ErrJobProfileNotFound) {
			t.Fatalf("err = %v, want the unknown profile", err)
		}
		p.wantRolledBack(f.ID)
	})
	t.Run("product 403 + host: the disallowed profile is a 403 and the input stays unattached", func(t *testing.T) {
		p := newPIsoFix(t)
		prod, tok := p.je.seedProduct(t, p.userID, []string{"research"}) // allowed no site list
		req, f := p.siteInput(productCaller(p.userID, prod, tok))
		p.svc.p.IsolatedProviderHosts = []string{pisoOther}
		if _, err := p.svc.CreateJobRun(p.env.ctx, req); !errors.Is(err, ErrJobProfileNotAllowed) {
			t.Fatalf("err = %v, want ErrJobProfileNotAllowed", err)
		}
		p.wantRolledBack(f.ID)
	})
	t.Run("product allowed, host unlisted: the host refuses a product caller too", func(t *testing.T) {
		p := newPIsoFix(t)
		prod, tok := p.je.seedProduct(t, p.userID, []string{"research"})
		p.je.allow(t, prod, p.profileID)
		req, f := p.siteInput(productCaller(p.userID, prod, tok))
		p.svc.p.IsolatedProviderHosts = []string{pisoOther}
		if _, err := p.svc.CreateJobRun(p.env.ctx, req); !errors.Is(err, ErrProviderHostNotAdmittedIsolated) {
			t.Fatalf("err = %v, want provider_host_not_admitted_isolated", err)
		}
		p.wantRolledBack(f.ID)
	})
	t.Run("host + over-cap: the host speaks; with the host listed the cap does", func(t *testing.T) {
		p := newPIsoFix(t)
		p.svc.SetHealthSettings(jobCapFake{cap: 1})
		p.mustCreate() // the owner's one active job
		req, f := p.siteInput(cliCaller(p.userID))
		p.svc.p.IsolatedProviderHosts = []string{pisoOther}
		if _, err := p.svc.CreateJobRun(p.env.ctx, req); !errors.Is(err, ErrProviderHostNotAdmittedIsolated) {
			t.Fatalf("err = %v, want provider_host_not_admitted_isolated before the cap", err)
		}
		p.svc.p.IsolatedProviderHosts = []string{pisoLaneHost}
		if _, err := p.svc.CreateJobRun(p.env.ctx, req); !errors.Is(err, ErrJobOverCap) {
			t.Fatalf("err = %v, want the cap once the host is admitted", err)
		}
		if _, _, _, attached := p.createdRows(f.ID); attached.Valid {
			t.Fatalf("the input file is attached to %v after a refused create", attached)
		}
	})
	t.Run("host + model: the host speaks", func(t *testing.T) {
		p := newPIsoFixMap(t, pvJobNoSonnetMap)
		req, f := p.siteInput(cliCaller(p.userID))
		p.svc.p.IsolatedProviderHosts = []string{pisoOther}
		if _, err := p.svc.CreateJobRun(p.env.ctx, req); !errors.Is(err, ErrProviderHostNotAdmittedIsolated) {
			t.Fatalf("err = %v, want provider_host_not_admitted_isolated before the model", err)
		}
		p.wantRolledBack(f.ID)
		p.svc.p.IsolatedProviderHosts = []string{pisoLaneHost}
		if _, err := p.svc.CreateJobRun(p.env.ctx, req); !errors.Is(err, ErrProviderModelUnmapped) {
			t.Fatalf("err = %v, want the model refusal once the host is admitted", err)
		}
		p.wantRolledBack(f.ID)
	})
}

// ---------------------------------------------------------------------------------------------
// Claim: the host recheck, per-user key.
// ---------------------------------------------------------------------------------------------

// TestProviderSiteListJobClaimHostRecheckLiveDB: the claim re-checks the host with the api's CURRENT list.
// A queued job whose host was removed is refused at assembly on the NEXT claim (a second Service started
// with another list over the same database): terminal credential_unavailable, no ciphertext read, no fetch
// credential and no snapshot. A host removed between assembly and the final locked recheck delivers no
// payload: assembly opened the credential, the recheck refuses it, and the exact claim fails terminally,
// once, and never parks.
//
// MUTATION CHECK: deleting the assembly check (provider_claim.go, assembleUserKeyBinding) fails the first
// subtest; deleting lockedUserKeyRefusal's check fails the second.
func TestProviderSiteListJobClaimHostRecheckLiveDB(t *testing.T) {
	t.Run("next claim: a second service with another host list refuses at assembly", func(t *testing.T) {
		p := newPIsoFix(t)
		r := p.mustCreateSite()
		w := p.laneWorker(r)
		svc2 := p.cloneService(pisoOther)
		trace := traceService(t, p.env, svc2, false, nil)
		payload, err := svc2.Claim(p.env.ctx, w, nil)
		if err != nil || payload != nil {
			t.Fatalf("Claim = (%v, %v), want nothing delivered", payload != nil, err)
		}
		got := p.wantFailedTerminally(r.ID, holdProviderHostNotAdmittedIsolated)
		if n := strings.Count(got.FailureReason.String, holdProviderHostNotAdmittedIsolated); n != 1 {
			t.Fatalf("failure_reason %q carries %s %d times, want once", got.FailureReason.String, holdProviderHostNotAdmittedIsolated, n)
		}
		p.wantAssemblyRefusal(r.ID)
		if trace.anyMentions("-- name: GetUserSecretCiphertextByID ") {
			t.Fatal("the refused claim read the key's ciphertext")
		}
	})
	t.Run("the same list that admitted the job claims it", func(t *testing.T) {
		p := newPIsoFix(t)
		r := p.mustCreateSite()
		svc2 := p.cloneService(pisoLaneHost)
		payload, err := svc2.Claim(p.env.ctx, p.laneWorker(r), nil)
		if err != nil || payload == nil || payload.RunID != r.ID.String() {
			t.Fatalf("Claim = (%+v, %v), want the job", payload, err)
		}
	})
	t.Run("final recheck: the host removed between assembly and the recheck delivers nothing", func(t *testing.T) {
		p := newPIsoFix(t)
		r := p.mustCreateSite()
		w := p.laneWorker(r)
		ran := 0
		p.svc.claimHooks = &claimTestHooks{afterAssembly: func(_ context.Context, run store.Run, payload *ClaimPayload, err error) {
			if run.ID != r.ID {
				return
			}
			ran++
			if err != nil || payload == nil || payload.Secrets.Provider == nil || payload.Secrets.Provider.Credential != p.plain {
				t.Errorf("assembly must succeed with the opened credential: payload=%v err=%v", payload != nil, err)
			}
			p.svc.p.IsolatedProviderHosts = []string{pisoOther}
		}}
		t.Cleanup(func() { p.svc.claimHooks = nil })
		payload, err := p.claim(w)
		if err != nil || payload != nil {
			t.Fatalf("Claim = (%v, %v), want no payload delivered", payload != nil, err)
		}
		if ran != 1 {
			t.Fatalf("the hook ran %d times, want once (between assembly and the finisher)", ran)
		}
		got := p.wantFailedTerminally(r.ID, holdProviderHostNotAdmittedIsolated)
		if n := strings.Count(got.FailureReason.String, holdProviderHostNotAdmittedIsolated); n != 1 {
			t.Fatalf("failure_reason %q carries %s %d times, want once", got.FailureReason.String, holdProviderHostNotAdmittedIsolated, n)
		}
		if got.Status != "failed" || got.HoldReason.Valid || got.PauseMode.Valid {
			t.Fatalf("status=%s hold=%v pause=%v, want failed and never paused", got.Status, got.HoldReason, got.PauseMode)
		}
		// The fetch credential minted before the recheck stores only its hash, and the terminal status
		// revoked it: nothing usable remains.
		var revoked pgtype.Timestamptz
		if err := p.aux.QueryRow(p.env.ctx, `SELECT revoked_at FROM run_fetch_credentials WHERE run_id = $1`, r.ID).Scan(&revoked); err != nil || !revoked.Valid {
			t.Fatalf("the minted fetch credential: revoked_at=%v err=%v, want it revoked by the terminal status", revoked, err)
		}
	})
}

// TestProviderSiteListJobBindingChangesLiveDB: what changes after create. The owner's source changing or
// clearing never touches the frozen job; a revoked or replaced key is stale and outranks the host; and the
// precedence of a personal-key site-list job at assembly is stale, then destination, then host.
func TestProviderSiteListJobBindingChangesLiveDB(t *testing.T) {
	t.Run("the source changed after create: the job still runs on its frozen binding", func(t *testing.T) {
		for _, change := range []struct {
			name string
			do   func(p *pisoFix)
		}{
			{"the owner selects another provider", func(p *pisoFix) { p.addAlt(); p.selectAltDirect() }},
			{"the owner clears the source", func(p *pisoFix) {
				p.env.exec(`UPDATE users SET claude_provider_id = NULL, claude_provider_scope_id = NULL WHERE id = $1`, p.userID)
			}},
		} {
			t.Run(change.name, func(t *testing.T) {
				p := newPIsoFix(t)
				r := p.mustCreateSite()
				change.do(p)
				payload, err := p.claim(p.laneWorker(r))
				if err != nil || payload == nil || payload.RunID != r.ID.String() {
					t.Fatalf("Claim = (%+v, %v), want the job", payload, err)
				}
				b := payload.Secrets.Provider
				if b == nil || b.ProviderID != p.provider.String() || b.Credential != p.plain {
					t.Fatalf("binding = %+v, want the frozen provider %s and its key", b, p.provider)
				}
			})
		}
	})
	t.Run("a revoked or replaced key is stale, and stale outranks the host", func(t *testing.T) {
		for _, change := range []struct {
			name string
			do   func(p *pisoFix)
		}{
			{"the key is disabled", func(p *pisoFix) {
				p.env.exec(`UPDATE user_secrets SET disabled_at = now(), enablement_rev = enablement_rev + 1 WHERE id = $1`, p.key)
			}},
			{"the key is rotated", func(p *pisoFix) {
				p.env.exec(`UPDATE user_secrets SET enablement_rev = enablement_rev + 1 WHERE id = $1`, p.key)
			}},
			{"the key is deleted and replaced by a new one", func(p *pisoFix) {
				p.env.exec(`DELETE FROM user_secrets WHERE id = $1`, p.key)
				seedSealedKey(p.t, p.env, p.userID, p.provider, "gw-key-REPLACED-"+uuid.NewString())
			}},
		} {
			t.Run(change.name, func(t *testing.T) {
				p := newPIsoFix(t)
				r := p.mustCreateSite()
				change.do(p)
				p.svc.p.IsolatedProviderHosts = []string{pisoOther} // the host is ALSO refused
				p.claimRefusedAs(r, holdProviderBindingStale, holdProviderHostNotAdmittedIsolated)
				p.wantAssemblyRefusal(r.ID)
			})
		}
	})
	t.Run("precedence: stale, then destination, then host", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			faults func(p *pisoFix)
			want   string
			not    []string
		}{
			{"stale + destination + host", func(p *pisoFix) {
				p.env.exec(`UPDATE user_secrets SET enablement_rev = enablement_rev + 1 WHERE id = $1`, p.key)
				p.svc.p.ProviderAllowedBaseURLs = []string{pcOtherURL}
				p.svc.p.IsolatedProviderHosts = []string{pisoOther}
			}, holdProviderBindingStale, []string{holdProviderDestinationNotAllowed, holdProviderHostNotAdmittedIsolated}},
			{"destination + host", func(p *pisoFix) {
				p.svc.p.ProviderAllowedBaseURLs = []string{pcOtherURL}
				p.svc.p.IsolatedProviderHosts = []string{pisoOther}
			}, holdProviderDestinationNotAllowed, []string{holdProviderBindingStale, holdProviderHostNotAdmittedIsolated}},
			{"host alone", func(p *pisoFix) { p.svc.p.IsolatedProviderHosts = []string{pisoOther} },
				holdProviderHostNotAdmittedIsolated, []string{holdProviderBindingStale, holdProviderDestinationNotAllowed}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				p := newPIsoFix(t)
				r := p.mustCreateSite()
				tc.faults(p)
				p.claimRefusedAs(r, tc.want, tc.not...)
			})
		}
	})
}

// TestProviderSiteListJobDeliveredLiveDB: a fully capable lane worker is delivered the claim through the
// final recheck, with secrets.provider present and nothing else of the vendor, forge or repo material; the
// delivered claim carries the model map's default model, the fetch grant and the site list.
//
// MUTATION CHECK: dropping the provider re-attach in isolateClaimKeeping makes this red: the final recheck
// refuses the payload without a binding as provider_binding_stale and nothing is delivered.
func TestProviderSiteListJobDeliveredLiveDB(t *testing.T) {
	p := newPIsoFix(t)
	r := p.mustCreateSite()
	w := p.laneWorker(r)
	payload, err := p.claim(w)
	if err != nil || payload == nil || payload.RunID != r.ID.String() || payload.Job == nil {
		t.Fatalf("Claim = (%+v, %v), want the site-list provider job", payload, err)
	}
	b := payload.Secrets.Provider
	if b == nil || b.ProviderID != p.provider.String() || b.Revision != 1 || b.Engine != "claude" || b.BaseURL != pvBase || b.Credential != p.plain || b.ModelMap["sonnet"].Model != "corp-sonnet" {
		t.Fatalf("secrets.provider = %+v, want the frozen binding with the owner's gateway key", b)
	}
	s := payload.Secrets
	if s.AnthropicOAuthToken != "" || s.ForgePAT != "" || s.ForgeUsername != "" || s.ForgeFetchPAT != "" || s.Codex != nil || s.RunEnv != nil || s.RunEnvRedact != nil {
		t.Fatalf("secrets = %+v, want only the provider binding", s)
	}
	f := payload.IsolatedFetch
	if f == nil || !strings.HasPrefix(f.Credential, "uzf_") || f.Profile != p.profile || !slices.Equal(f.Hosts, []string{"docs.example.com"}) {
		t.Fatalf("isolated_fetch = %+v, want the fetch grant on the site list %q", f, p.profile)
	}
	if payload.Repo.URL != "" || payload.Repo.CloneURL != "" || len(payload.Agents) != 0 || payload.IssueComments != nil {
		t.Fatalf("the claim carries repo or forge material: %+v", payload.Repo)
	}
	if payload.Config.DefaultModel == nil || *payload.Config.DefaultModel != "sonnet" || !modelMapped(b.ModelMap, *payload.Config.DefaultModel) {
		t.Fatalf("default_model = %v, want the mapped canonical alias", payload.Config.DefaultModel)
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"provider":{`) || strings.Contains(string(raw), `"codex"`) || strings.Contains(string(raw), `"run_env"`) {
		t.Fatalf("the wire claim's secrets are wrong: %s", secretsKeys(t, raw))
	}
	if got := mustRun(t, p.env, r.ID); got.Status != "claimed" {
		t.Fatalf("status = %s, want claimed", got.Status)
	}
	p.wantNoVendor(r.ID)
	if n := p.fetchCredentialRows(r.ID); n != 1 {
		t.Fatalf("fetch credential rows = %d, want 1 (minted for the delivered claim)", n)
	}
}

// secretsKeys names the keys of the secrets object of a marshalled claim, never their values.
func secretsKeys(t *testing.T, raw []byte) []string {
	t.Helper()
	var c struct {
		Secrets map[string]json.RawMessage `json:"secrets"`
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(c.Secrets))
	for k := range c.Secrets {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// ---------------------------------------------------------------------------------------------
// Fleet: the capability census of a provider site-list job.
// ---------------------------------------------------------------------------------------------

// isolatedDemand lists, at one instant, which of the three ephemeral-provisioning queries list the run.
func (p *pisoFix) isolatedDemand(runID uuid.UUID) (isolated, unplaceable, saturated bool) {
	p.t.Helper()
	now := time.Now()
	ts := func(d time.Duration) pgtype.Timestamptz { return pgtype.Timestamptz{Time: now.Add(-d), Valid: true} }
	p.env.exec(`UPDATE users SET ephemeral_workers_enabled = true WHERE id = $1`, p.userID)
	iso, err := p.env.q.ListIsolatedQueuedRunsForEphemeral(p.env.ctx, store.ListIsolatedQueuedRunsForEphemeralParams{
		BackgroundGraceCutoff: ts(15 * time.Minute), MaxRows: 1000, MaxPerUser: 100,
	})
	if err != nil {
		p.t.Fatalf("ListIsolatedQueuedRunsForEphemeral: %v", err)
	}
	for _, r := range iso {
		isolated = isolated || r.ID == runID
	}
	unp, err := p.env.q.ListUnplaceableQueuedRunsForEphemeral(p.env.ctx, store.ListUnplaceableQueuedRunsForEphemeralParams{
		BackgroundGraceCutoff: ts(15 * time.Minute), StaleRequeueCutoff: StaleRequeueCutoff(now, 5*time.Minute), AffinityCutoff: ts(25 * time.Minute),
		EphemeralLease: LeaseInterval(0), MaxPerUser: 1000, MaxRows: 10000,
		CrossCheckEvaluatedAt: pgtype.Timestamptz{Time: now, Valid: true}, CrossCheckAffinityCutoff: ts(2 * time.Minute),
		CodexCuratedModels: codexCuratedModelsSlice(), DockerRepoAllowlist: []uuid.UUID{},
	})
	if err != nil {
		p.t.Fatalf("ListUnplaceableQueuedRunsForEphemeral: %v", err)
	}
	for _, r := range unp {
		unplaceable = unplaceable || r.ID == runID
	}
	sat, err := p.env.q.ListSaturationQueuedRunsForEphemeral(p.env.ctx, store.ListSaturationQueuedRunsForEphemeralParams{
		BackgroundGraceCutoff: ts(15 * time.Minute), StaleRequeueCutoff: StaleRequeueCutoff(now, 5*time.Minute), AffinityCutoff: ts(25 * time.Minute),
		SaturationDelay: LeaseInterval(0), EphemeralLease: LeaseInterval(0), MaxPerUser: 1000, MaxRows: 10000,
		CrossCheckEvaluatedAt: pgtype.Timestamptz{Time: now, Valid: true}, CrossCheckAffinityCutoff: ts(2 * time.Minute),
		CodexCuratedModels: codexCuratedModelsSlice(), DockerRepoAllowlist: []uuid.UUID{},
	})
	if err != nil {
		p.t.Fatalf("ListSaturationQueuedRunsForEphemeral: %v", err)
	}
	for _, r := range sat {
		saturated = saturated || r.ID == runID
	}
	return
}

// TestProviderSiteListJobFleetLiveDB: a provider site-list job is claimable and counted only by a lane
// worker advertising claude_provider_isolated_v1, at ClaimRun and CountOnlineWorkersClaimableForRun, while
// the isolated-demand query (capability-blind) lists it before any worker is bound and the two other
// provisioning queries never do. The old-worker fixture is the real pre-M3 lane worker: every lane job
// capability and ONLY the new one missing. An ordinary provider job is the control.
//
// MUTATION CHECK: deleting the new term from ClaimRun's primary clause lets the old lane worker claim; from
// CountOnlineWorkersClaimableForRun makes the old worker count; the forms test pins every occurrence.
func TestProviderSiteListJobFleetLiveDB(t *testing.T) {
	t.Run("demand while queued with no bound worker: the isolated trigger lists it, the others never do", func(t *testing.T) {
		p := newPIsoFix(t)
		site := p.mustCreateSite()
		ordinary := p.mustCreate() // control: an ordinary (non-site-list) provider job
		isolated, unplaceable, saturated := p.isolatedDemand(site.ID)
		if !isolated || unplaceable || saturated {
			t.Fatalf("site-list job: isolated=%t unplaceable=%t saturated=%t, want listed by the isolated trigger only", isolated, unplaceable, saturated)
		}
		isolatedO, unplaceableO, _ := p.isolatedDemand(ordinary.ID)
		if isolatedO || !unplaceableO {
			t.Fatalf("ordinary provider job: isolated=%t unplaceable=%t, want unplaceable demand and never the isolated trigger", isolatedO, unplaceableO)
		}
	})
	t.Run("the pre-M3 lane worker (only the new capability missing) never claims and is not counted", func(t *testing.T) {
		p := newPIsoFix(t)
		r := p.mustCreateSite()
		old := p.laneWorker(r, pisoOldLaneCaps...)
		if slices.Contains(old.ProtocolCapabilities, "claude_provider_isolated_v1") {
			t.Fatalf("setup: the old worker stored %v", old.ProtocolCapabilities)
		}
		if n := p.claimable(r.ID); n != 0 {
			t.Fatalf("claimable workers = %d, want 0", n)
		}
		if _, err := p.tryLaneClaim(old); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("ClaimRun by the pre-M3 lane worker = %v, want no rows", err)
		}
		if payload, err := p.claim(old); err != nil || payload != nil {
			t.Fatalf("Claim = (%v, %v), want idle", payload != nil, err)
		}
		if got := mustRun(t, p.env, r.ID).Status; got != "queued" {
			t.Fatalf("status = %s, want queued through the refused claims", got)
		}
	})
	t.Run("an ordinary provider-capable worker never claims it (the lane clause)", func(t *testing.T) {
		p := newPIsoFix(t)
		r := p.mustCreateSite()
		w := p.je.seedWorkerRow(t, p.userID, false, nil, pisoFullCaps...)
		if n := p.claimable(r.ID); n != 0 {
			t.Fatalf("claimable workers = %d, want 0", n)
		}
		if _, err := p.tryClaim(w, false, pisoFullCaps); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("ClaimRun by a non-lane worker = %v, want no rows", err)
		}
	})
	t.Run("the fully capable lane worker is counted and claims it", func(t *testing.T) {
		p := newPIsoFix(t)
		r := p.mustCreateSite()
		w := p.laneWorker(r)
		if n := p.claimable(r.ID); n != 1 {
			t.Fatalf("claimable workers = %d, want 1", n)
		}
		run, err := p.tryLaneClaim(w)
		if err != nil || run.ID != r.ID || run.Status != "claimed" {
			t.Fatalf("ClaimRun = (%v %s, %v), want the job claimed", run.ID, run.Status, err)
		}
	})
	t.Run("a vendor site-list job is claimable by the pre-M3 lane worker (control)", func(t *testing.T) {
		p := newPIsoFix(t)
		p.env.exec(`UPDATE users SET claude_provider_id = NULL, claude_provider_scope_id = NULL WHERE id = $1`, p.userID)
		p.env.exec(`UPDATE user_secrets SET is_default = true WHERE id = $1`, p.token)
		r := p.mustCreateSite()
		p.wantVendorJob(r)
		old := p.laneWorker(r, pisoOldLaneCaps...)
		if n := p.claimable(r.ID); n != 1 {
			t.Fatalf("claimable workers = %d, want 1: the new term is for provider jobs only", n)
		}
		if run, err := p.tryLaneClaim(old); err != nil || run.ID != r.ID {
			t.Fatalf("ClaimRun by the pre-M3 lane worker = (%v, %v), want the vendor site-list job", run.ID, err)
		}
	})
	t.Run("an ordinary provider job is claimable without the isolated capability (control)", func(t *testing.T) {
		p := newPIsoFix(t)
		ordinary := p.mustCreate()
		w := p.je.seedWorkerRow(t, p.userID, false, nil, pjobFullWorkerCaps...)
		if n := p.claimable(ordinary.ID); n != 1 {
			t.Fatalf("claimable workers = %d, want 1", n)
		}
		if run, err := p.tryClaim(w, false, pjobFullWorkerCaps); err != nil || run.ID != ordinary.ID {
			t.Fatalf("ClaimRun = (%v, %v), want the ordinary provider job", run.ID, err)
		}
	})
}

// TestProviderSiteListJobSweepLiveDB: the unservable-ephemeral sweep reaps a run-bound lane worker that
// registered without claude_provider_isolated_v1 for a provider site-list job (no_job_capable_worker, with
// the capability named), and leaves a fully capable one and a vendor site-list job's pre-M3 worker alone.
//
// MUTATION CHECK: removing the new term from LockUnservableEphemeralJobWorkers (or placing it outside its
// NOT group) turns the first subtest or the second red.
func TestProviderSiteListJobSweepLiveDB(t *testing.T) {
	const deadline = 10 * time.Minute
	t.Run("the pre-M3 lane worker of a provider site-list job is reaped and the job fails", func(t *testing.T) {
		p := newPIsoFix(t)
		r := p.mustCreateSite()
		w := p.laneWorker(r, pisoOldLaneCaps...)
		n, err := p.svc.FailJobsWithUnservableEphemeral(p.env.ctx, deadline)
		if err != nil || n != 1 {
			t.Fatalf("sweeper = %d, %v; want 1 failed job", n, err)
		}
		got := mustRun(t, p.env, r.ID)
		if got.Status != "failed" || got.FailOrigin.String != "no_job_capable_worker" || !strings.Contains(got.FailureReason.String, "claude_provider_isolated_v1") {
			t.Fatalf("job = %s / %q / %q, want failed / no_job_capable_worker naming claude_provider_isolated_v1", got.Status, got.FailOrigin.String, got.FailureReason.String)
		}
		if p.je.workerExists(t, w.ID) {
			t.Fatal("the unservable ephemeral worker row must be deleted")
		}
	})
	t.Run("a fully capable bound lane worker is not swept", func(t *testing.T) {
		p := newPIsoFix(t)
		r := p.mustCreateSite()
		w := p.laneWorker(r)
		if n, err := p.svc.FailJobsWithUnservableEphemeral(p.env.ctx, deadline); err != nil || n != 0 {
			t.Fatalf("sweeper = %d, %v; want 0", n, err)
		}
		if got := mustRun(t, p.env, r.ID).Status; got != "queued" || !p.je.workerExists(t, w.ID) {
			t.Fatalf("job status = %s, worker kept = %t; want a queued job and its worker left alone", got, p.je.workerExists(t, w.ID))
		}
	})
	t.Run("a vendor site-list job on the pre-M3 lane worker is not swept", func(t *testing.T) {
		p := newPIsoFix(t)
		p.env.exec(`UPDATE users SET claude_provider_id = NULL, claude_provider_scope_id = NULL WHERE id = $1`, p.userID)
		p.env.exec(`UPDATE user_secrets SET is_default = true WHERE id = $1`, p.token)
		r := p.mustCreateSite()
		p.wantVendorJob(r)
		w := p.laneWorker(r, pisoOldLaneCaps...)
		if n, err := p.svc.FailJobsWithUnservableEphemeral(p.env.ctx, deadline); err != nil || n != 0 {
			t.Fatalf("sweeper = %d, %v; want 0 (the vendor job's worker is capable)", n, err)
		}
		if got := mustRun(t, p.env, r.ID).Status; got != "queued" || !p.je.workerExists(t, w.ID) {
			t.Fatalf("vendor job status = %s, worker kept = %t; want it left alone", got, p.je.workerExists(t, w.ID))
		}
	})
}
