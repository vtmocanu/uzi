package workersvc

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/fetchctl"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// provider_isolated_test.go is the database-free half of PRD #4322 M3's server side: the host decision of
// an isolated provider job (a site-list job under a selected provider source), its placement at the claim
// seams (assembly before any ciphertext read, the final locked recheck), the worker-capability backstop and
// the kept provider binding of an isolated job claim. The statements and the claim path itself run in
// provider_isolated_*_livedb_test.go.

// TestIsolatedProviderHostAdmitted: the pure, fail-closed host decision.
func TestIsolatedProviderHostAdmitted(t *testing.T) {
	list := []string{"gw.example.com"}
	for _, tc := range []struct {
		name  string
		url   string
		hosts []string
		want  bool
	}{
		{"a listed host, no port", "https://gw.example.com/anthropic", list, true},
		{"a listed host, the explicit default port", "https://gw.example.com:443/anthropic", list, true},
		{"a listed host, no path", "https://gw.example.com", list, true},
		{"one of several entries", "https://gw.example.com/x", []string{"other.example.net", "gw.example.com"}, true},
		{"a port other than 443", "https://gw.example.com:8443/anthropic", list, false},
		{"port 80 over https", "https://gw.example.com:80/anthropic", list, false},
		{"a port that is no number", "https://gw.example.com:abc/anthropic", list, false},
		{"plain http", "http://gw.example.com/anthropic", list, false},
		{"an unknown scheme", "ftp://gw.example.com/anthropic", list, false},
		{"no scheme", "gw.example.com/anthropic", list, false},
		{"http loopback by name", "http://localhost:8080/x", []string{"localhost"}, false},
		{"https loopback by name, even when somehow listed", "https://localhost/x", []string{"localhost"}, false},
		{"a loopback subdomain, even when somehow listed", "https://gw.localhost/x", []string{"gw.localhost"}, false},
		{"https IPv4 loopback, even when somehow listed", "https://127.0.0.1/x", []string{"127.0.0.1"}, false},
		{"https IPv6 loopback, even when somehow listed", "https://[::1]/x", []string{"::1"}, false},
		{"an IP literal that is no loopback is no list entry", "https://203.0.113.7/x", list, false},
		{"the host is compared lowercased", "https://GW.Example.COM/anthropic", list, true},
		{"an uppercase list entry never matches", "https://gw.example.com/anthropic", []string{"GW.example.com"}, false},
		{"a trailing dot is a different name", "https://gw.example.com./anthropic", list, false},
		{"a longer name sharing the suffix", "https://evil-gw.example.com/anthropic", list, false},
		{"a subdomain of a listed name", "https://x.gw.example.com/anthropic", list, false},
		{"an empty list admits nothing", "https://gw.example.com/anthropic", nil, false},
		{"an empty non-nil list admits nothing", "https://gw.example.com/anthropic", []string{}, false},
		{"api.anthropic.com is not implicitly admitted", "https://api.anthropic.com/v1", list, false},
		{"api.anthropic.com is admitted when listed", "https://api.anthropic.com/v1", []string{"api.anthropic.com"}, true},
		{"userinfo is never admitted", "https://user:pw@gw.example.com/anthropic", list, false},
		{"a URL that does not parse", "https://gw.example.com/%zz", list, false},
		{"a URL with a control character", "https://gw.example.com/\x7f", list, false},
		{"the empty URL", "", list, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isolatedProviderHostAdmitted(tc.url, tc.hosts); got != tc.want {
				t.Fatalf("isolatedProviderHostAdmitted(%q, %v) = %t, want %t", tc.url, tc.hosts, got, tc.want)
			}
		})
	}
}

// TestWorkerSupportsProviderIsolatedJob: a profile-bound Claude JOB needs claude_provider_isolated_v1 on top
// of the provider and job capabilities; every other kind, and every engine other than Claude, is unchanged
// by the isolated input.
func TestWorkerSupportsProviderIsolatedJob(t *testing.T) {
	base := []string{capability.ClaudeProviderV1, capability.ClaudeProviderJobV1}
	withIso := append(append([]string{}, base...), capability.ClaudeProviderIsolatedV1)
	codexCaps := []string{capability.CodexProviderV1, capability.CodexHarnessV1, capability.CodexRuntimeV2, capability.CodexRuntimeV3, capability.CodexRuntimeV4}
	for _, tc := range []struct {
		name     string
		caps     []string
		engine   string
		kind     string
		isolated bool
		want     bool
	}{
		{"isolated job, the pre-M3 lane capabilities", base, harnessClaude, runkind.Job, true, false},
		{"isolated job, with the isolated capability", withIso, harnessClaude, runkind.Job, true, true},
		{"isolated job, the isolated capability alone", []string{capability.ClaudeProviderIsolatedV1}, harnessClaude, runkind.Job, true, false},
		{"isolated job, the isolated pair without the job capability", []string{capability.ClaudeProviderV1, capability.ClaudeProviderIsolatedV1}, harnessClaude, runkind.Job, true, false},
		{"isolated job, no capabilities", nil, harnessClaude, runkind.Job, true, false},
		{"ordinary provider job, the pre-M3 capabilities", base, harnessClaude, runkind.Job, false, true},
		{"ordinary provider job, with the isolated capability", withIso, harnessClaude, runkind.Job, false, true},
		{"isolated issue run: the Go lane gate refuses it, not this capability", base, harnessClaude, runkind.Issue, true, true},
		{"isolated judge: unchanged by the isolated input", append(append([]string{}, base...), capability.ClaudeProviderJudgeV1), harnessClaude, runkind.Judge, true, true},
		{"isolated cross-check: unchanged by the isolated input", append(append([]string{}, base...), capability.ClaudeProviderCheckerV1), harnessClaude, runkind.CrossCheck, true, true},
		{"codex isolated job: the Codex arm is unchanged", codexCaps, harnessCodex, runkind.Job, true, true},
		{"codex ordinary job", codexCaps, harnessCodex, runkind.Job, false, true},
		{"an unknown engine", withIso, "gemini", runkind.Job, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := workerSupportsProvider(store.Worker{ProtocolCapabilities: tc.caps}, tc.engine, tc.kind, providerKeyModeUser, tc.isolated); got != tc.want {
				t.Fatalf("workerSupportsProvider(%s, %s, isolated=%t) with %v = %t, want %t", tc.engine, tc.kind, tc.isolated, tc.caps, got, tc.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------------------------
// Claim assembly: the host decision precedes any ciphertext read.
// ---------------------------------------------------------------------------------------------

const (
	// pisoLaneHost is the host of pvBase, the provider base URL every fixture here freezes.
	pisoLaneHost = "gw.example.com"
	pisoOther    = "other.example.net"
)

// pisoFullCaps is a fully capable isolated-lane job worker for provider jobs.
var pisoFullCaps = []string{
	capability.JobRunnerV1, capability.JobFilesV1, capability.ClaudeProviderV1, capability.ClaudeProviderJobV1,
	capability.IsolatedFetchV1, capability.IsolatedJobV1, capability.ClaudeProviderIsolatedV1,
}

// pisoOldLaneCaps is the job-relevant subset (plan R6) of what a pre-M3 lane job worker advertised: the
// capabilities the provider job gates consult, minus claude_provider_isolated_v1. It does not list the
// worker's other, unrelated capabilities.
var pisoOldLaneCaps = []string{
	capability.JobRunnerV1, capability.JobFilesV1, capability.ClaudeProviderV1, capability.ClaudeProviderJobV1,
	capability.IsolatedFetchV1, capability.IsolatedJobV1,
}

// pisoReads counts the store statements the claim made (reads, and the one job-lane write), by name, and fails
// the test on any named in forbidden: the nil-embedded fakeStore panics on every method not overridden here, so
// an unexpected read fails loudly too.
type pisoReads struct {
	t         *testing.T
	forbidden map[string]bool
	counts    map[string]int
}

func newPisoReads(t *testing.T, forbidden ...string) *pisoReads {
	r := &pisoReads{t: t, forbidden: map[string]bool{}, counts: map[string]int{}}
	for _, f := range forbidden {
		r.forbidden[f] = true
	}
	return r
}

func (r *pisoReads) read(name string) {
	r.t.Helper()
	r.counts[name]++
	if r.forbidden[name] {
		r.t.Errorf("unexpected read of %s", name)
	}
}

// pisoUserStore is the personal-key claim read surface: the revision and key-metadata reads are served from
// fixtures; the ciphertext read (the first read inside secretopen.OpenByIDOfKind) is counted, and stops the
// claim with a plain error when it happens.
type pisoUserStore struct {
	*fakeStore
	reads *pisoReads
	rev   store.GetModelProviderRevisionForOwnerRow
	key   store.GetProviderBindingKeyByIDRow
}

func (s *pisoUserStore) GetModelProviderRevisionForOwner(context.Context, store.GetModelProviderRevisionForOwnerParams) (store.GetModelProviderRevisionForOwnerRow, error) {
	s.reads.read("GetModelProviderRevisionForOwner")
	return s.rev, nil
}

func (s *pisoUserStore) GetProviderBindingKeyByID(context.Context, store.GetProviderBindingKeyByIDParams) (store.GetProviderBindingKeyByIDRow, error) {
	s.reads.read("GetProviderBindingKeyByID")
	return s.key, nil
}

func (s *pisoUserStore) GetUserSecretCiphertextByID(context.Context, store.GetUserSecretCiphertextByIDParams) (store.GetUserSecretCiphertextByIDRow, error) {
	s.reads.read("GetUserSecretCiphertextByID")
	return store.GetUserSecretCiphertextByIDRow{}, errors.New("the ciphertext read stops the fake claim")
}

// ClearJobResultForRun is the one job-lane write ahead of the provider binding reads. It is a no-op here,
// but it is counted like a read so that a test can forbid it: a claim refused before any store access
// (the capability backstop in assembleClaim) must not reach it.
func (s *pisoUserStore) ClearJobResultForRun(context.Context, uuid.UUID) error {
	s.reads.read("ClearJobResultForRun")
	return nil
}

// pisoOperatorStore is the organization-funded claim read surface: identity, revision and grant are served
// from fixtures; the sealed-key read is counted and stops the claim.
type pisoOperatorStore struct {
	*fakeStore
	reads   *pisoReads
	rev     store.GetOperatorBindingRevisionRow
	cust    store.GetOperatorProviderKeyIdentityRow
	granted bool
}

func (s *pisoOperatorStore) GetOperatorBindingRevision(context.Context, store.GetOperatorBindingRevisionParams) (store.GetOperatorBindingRevisionRow, error) {
	s.reads.read("GetOperatorBindingRevision")
	return s.rev, nil
}

func (s *pisoOperatorStore) GetOperatorProviderKeyIdentity(context.Context, uuid.UUID) (store.GetOperatorProviderKeyIdentityRow, error) {
	s.reads.read("GetOperatorProviderKeyIdentity")
	return s.cust, nil
}

func (s *pisoOperatorStore) GetOperatorBindingGrant(context.Context, store.GetOperatorBindingGrantParams) (bool, error) {
	s.reads.read("GetOperatorBindingGrant")
	return s.granted, nil
}

func (s *pisoOperatorStore) GetOperatorProviderKeyForClaim(context.Context, store.GetOperatorProviderKeyForClaimParams) (store.GetOperatorProviderKeyForClaimRow, error) {
	s.reads.read("GetOperatorProviderKeyForClaim")
	return store.GetOperatorProviderKeyForClaimRow{}, errors.New("the sealed-key read stops the fake claim")
}

// pisoIsolatedJob is a profile-bound, provider-bound Claude job row in the given key mode.
func pisoIsolatedJob(mode string) store.Run {
	run := providerBoundRow(runkind.Job)
	run.ModelProviderKeyMode = pgtype.Text{String: mode, Valid: true}
	run.EgressProfileID = pgtype.UUID{Bytes: uuid.New(), Valid: true}
	return run
}

func pisoParams(hosts ...string) Params {
	p := testParams()
	p.ProviderAllowedBaseURLs = []string{pvBase}
	p.IsolatedProviderHosts = hosts
	return p
}

func pisoUser(t *testing.T, run store.Run, reads *pisoReads, hosts ...string) (*Service, *pisoUserStore) {
	t.Helper()
	pid := uuid.UUID(run.ModelProviderID.Bytes)
	fs := &pisoUserStore{
		fakeStore: &fakeStore{}, reads: reads,
		rev: store.GetModelProviderRevisionForOwnerRow{ProviderID: pid, Revision: run.ModelProviderRevision.Int32, Protocol: "anthropic_messages",
			BaseUrl: pvBase, AuthStyle: "bearer", ModelMap: []byte(pvDefaultMap), Engine: harnessClaude},
		key: store.GetProviderBindingKeyByIDRow{ID: uuid.UUID(run.ModelProviderKeySecretID.Bytes), Kind: store.KindAnthropicCompatibleKey,
			ProviderID: pgtype.UUID{Bytes: pid, Valid: true}, EnablementRev: run.ModelProviderKeyRev.Int64},
	}
	return New(fs, newBox(t), pisoParams(hosts...)), fs
}

func pisoOperator(t *testing.T, run store.Run, reads *pisoReads, hosts ...string) (*Service, *pisoOperatorStore) {
	t.Helper()
	pid := uuid.UUID(run.ModelProviderID.Bytes)
	fs := &pisoOperatorStore{
		fakeStore: &fakeStore{}, reads: reads, granted: true,
		rev: store.GetOperatorBindingRevisionRow{ProviderID: pid, Revision: run.ModelProviderRevision.Int32, Protocol: "anthropic_messages",
			BaseUrl: pvBase, AuthStyle: "bearer", ModelMap: []byte(pvDefaultMap), Engine: harnessClaude},
		cust: store.GetOperatorProviderKeyIdentityRow{ID: uuid.UUID(run.ModelProviderKeySecretID.Bytes), KeyRev: run.ModelProviderKeyRev.Int64},
	}
	return New(fs, newBox(t), pisoParams(hosts...)), fs
}

func pisoWantRefusal(t *testing.T, err error, reason string) {
	t.Helper()
	r, ok := isProviderClaimRefusal(err)
	if !ok || r.Reason != reason {
		t.Fatalf("err = %v, want the typed provider refusal %q", err, reason)
	}
}

// TestIsolatedProviderHostRefusedAtAssemblyReadsNoCiphertext: for an isolated provider job whose host is not
// listed, assembly refuses with provider_host_not_admitted_isolated AFTER the metadata, identity, grant and
// destination reads and BEFORE the ciphertext read, so nothing is read from the vault or custody row and
// nothing is decrypted. The same job with a listed host reaches the ciphertext read, so the fake counts what
// it is meant to count; and a job without an egress profile is never subject to the host decision.
//
// MUTATION CHECK: moving the host check after secretopen.OpenByIDOfKind (personal) or after
// GetOperatorProviderKeyForClaim (operator) turns the refusal subtests red.
func TestIsolatedProviderHostRefusedAtAssemblyReadsNoCiphertext(t *testing.T) {
	wkr := store.Worker{ProtocolCapabilities: pisoFullCaps, IsolatedLane: true}
	t.Run("personal key", func(t *testing.T) {
		run := pisoIsolatedJob(providerKeyModeUser)
		reads := newPisoReads(t, "GetUserSecretCiphertextByID")
		svc, _ := pisoUser(t, run, reads, pisoOther)
		_, err := svc.assembleProviderBinding(context.Background(), wkr, run)
		pisoWantRefusal(t, err, holdProviderHostNotAdmittedIsolated)
		if !errors.Is(err, ErrProviderHostNotAdmittedIsolated) {
			t.Fatalf("err = %v does not match ErrProviderHostNotAdmittedIsolated", err)
		}
		if n := reads.counts["GetUserSecretCiphertextByID"]; n != 0 {
			t.Fatalf("ciphertext reads = %d, want 0", n)
		}
		if reads.counts["GetModelProviderRevisionForOwner"] != 1 || reads.counts["GetProviderBindingKeyByID"] != 1 {
			t.Fatalf("the metadata reads = %v, want one revision and one key read before the decision", reads.counts)
		}
	})
	t.Run("personal key, listed host reaches the ciphertext read", func(t *testing.T) {
		run := pisoIsolatedJob(providerKeyModeUser)
		reads := newPisoReads(t)
		svc, _ := pisoUser(t, run, reads, pisoLaneHost)
		_, err := svc.assembleProviderBinding(context.Background(), wkr, run)
		if _, ok := isProviderClaimRefusal(err); ok || err == nil {
			t.Fatalf("err = %v, want the fake's ciphertext stop, not a provider refusal", err)
		}
		if n := reads.counts["GetUserSecretCiphertextByID"]; n != 1 {
			t.Fatalf("ciphertext reads = %d, want exactly 1 (the control reaches the open)", n)
		}
	})
	t.Run("personal key, no egress profile: the host list is never consulted", func(t *testing.T) {
		run := pisoIsolatedJob(providerKeyModeUser)
		run.EgressProfileID = pgtype.UUID{}
		reads := newPisoReads(t)
		svc, _ := pisoUser(t, run, reads) // an EMPTY list refuses every host of an isolated job
		if _, err := svc.assembleProviderBinding(context.Background(), wkr, run); err == nil || errors.Is(err, ErrProviderHostNotAdmittedIsolated) {
			t.Fatalf("err = %v, want the ciphertext stop of an ordinary provider job", err)
		}
		if n := reads.counts["GetUserSecretCiphertextByID"]; n != 1 {
			t.Fatalf("ciphertext reads = %d, want 1", n)
		}
	})
	t.Run("personal key, a binding that is stale outranks the host", func(t *testing.T) {
		run := pisoIsolatedJob(providerKeyModeUser)
		reads := newPisoReads(t, "GetUserSecretCiphertextByID")
		svc, fs := pisoUser(t, run, reads, pisoOther)
		fs.key.EnablementRev++ // the frozen key was rotated
		_, err := svc.assembleProviderBinding(context.Background(), wkr, run)
		pisoWantRefusal(t, err, holdProviderBindingStale)
	})
	t.Run("personal key, a destination off the allowlist outranks the host", func(t *testing.T) {
		run := pisoIsolatedJob(providerKeyModeUser)
		reads := newPisoReads(t, "GetUserSecretCiphertextByID")
		svc, _ := pisoUser(t, run, reads, pisoOther)
		svc.p.ProviderAllowedBaseURLs = []string{pcOtherURL}
		_, err := svc.assembleProviderBinding(context.Background(), wkr, run)
		pisoWantRefusal(t, err, holdProviderDestinationNotAllowed)
	})
	t.Run("operator key", func(t *testing.T) {
		run := pisoIsolatedJob(providerKeyModeOperator)
		reads := newPisoReads(t, "GetOperatorProviderKeyForClaim")
		svc, _ := pisoOperator(t, run, reads, pisoOther)
		_, err := svc.assembleProviderBinding(context.Background(), wkr, run)
		pisoWantRefusal(t, err, holdProviderHostNotAdmittedIsolated)
		if n := reads.counts["GetOperatorProviderKeyForClaim"]; n != 0 {
			t.Fatalf("sealed-key reads = %d, want 0", n)
		}
		for _, name := range []string{"GetOperatorBindingRevision", "GetOperatorProviderKeyIdentity", "GetOperatorBindingGrant"} {
			if reads.counts[name] != 1 {
				t.Fatalf("%s reads = %d, want 1 before the decision (reads = %v)", name, reads.counts[name], reads.counts)
			}
		}
	})
	t.Run("operator key, listed host reaches the sealed-key read", func(t *testing.T) {
		run := pisoIsolatedJob(providerKeyModeOperator)
		reads := newPisoReads(t)
		svc, _ := pisoOperator(t, run, reads, pisoLaneHost)
		_, err := svc.assembleProviderBinding(context.Background(), wkr, run)
		if _, ok := isProviderClaimRefusal(err); ok || err == nil {
			t.Fatalf("err = %v, want the fake's sealed-key stop, not a provider refusal", err)
		}
		if n := reads.counts["GetOperatorProviderKeyForClaim"]; n != 1 {
			t.Fatalf("sealed-key reads = %d, want exactly 1 (the control reaches the open)", n)
		}
	})
	t.Run("operator key, a revoked grant outranks the host", func(t *testing.T) {
		run := pisoIsolatedJob(providerKeyModeOperator)
		reads := newPisoReads(t, "GetOperatorProviderKeyForClaim")
		svc, fs := pisoOperator(t, run, reads, pisoOther)
		fs.granted = false
		_, err := svc.assembleProviderBinding(context.Background(), wkr, run)
		pisoWantRefusal(t, err, holdProviderNotGranted)
	})
	t.Run("operator key, a destination off the allowlist outranks the host", func(t *testing.T) {
		run := pisoIsolatedJob(providerKeyModeOperator)
		reads := newPisoReads(t, "GetOperatorProviderKeyForClaim")
		svc, _ := pisoOperator(t, run, reads, pisoOther)
		svc.p.ProviderAllowedBaseURLs = []string{pcOtherURL}
		_, err := svc.assembleProviderBinding(context.Background(), wkr, run)
		pisoWantRefusal(t, err, holdProviderDestinationNotAllowed)
	})
	t.Run("operator key, an identity that changed outranks the host", func(t *testing.T) {
		run := pisoIsolatedJob(providerKeyModeOperator)
		reads := newPisoReads(t, "GetOperatorProviderKeyForClaim")
		svc, fs := pisoOperator(t, run, reads, pisoOther)
		fs.cust.KeyRev++
		_, err := svc.assembleProviderBinding(context.Background(), wkr, run)
		pisoWantRefusal(t, err, holdProviderBindingStale)
	})
}

// pisoLockStore answers the locked recheck's reads of both key modes with fixtures: the recheck takes its q
// as the transaction-bound query surface, so this is passed as q and the Service's own store is never read.
type pisoLockStore struct {
	rev     store.GetModelProviderRevisionForOwnerRow
	key     store.GetProviderBindingKeyByIDRow
	op      store.GetOperatorBindingRevisionRow
	cust    store.GetOperatorProviderKeyIdentityRow
	granted bool
}

func (s *pisoLockStore) LockProviderBindingKeyForShareNowait(context.Context, store.LockProviderBindingKeyForShareNowaitParams) (store.LockProviderBindingKeyForShareNowaitRow, error) {
	return store.LockProviderBindingKeyForShareNowaitRow(s.key), nil
}

func (s *pisoLockStore) LockProviderBindingRevisionForKeyShareNowait(context.Context, store.LockProviderBindingRevisionForKeyShareNowaitParams) (store.LockProviderBindingRevisionForKeyShareNowaitRow, error) {
	return store.LockProviderBindingRevisionForKeyShareNowaitRow(s.rev), nil
}

func (s *pisoLockStore) LockOperatorBindingDefinitionForShareNowait(context.Context, uuid.UUID) (store.LockOperatorBindingDefinitionForShareNowaitRow, error) {
	return store.LockOperatorBindingDefinitionForShareNowaitRow{}, nil
}

func (s *pisoLockStore) LockOperatorBindingRevisionForKeyShareNowait(context.Context, store.LockOperatorBindingRevisionForKeyShareNowaitParams) (store.LockOperatorBindingRevisionForKeyShareNowaitRow, error) {
	return store.LockOperatorBindingRevisionForKeyShareNowaitRow(s.op), nil
}

func (s *pisoLockStore) GetOperatorProviderKeyIdentity(context.Context, uuid.UUID) (store.GetOperatorProviderKeyIdentityRow, error) {
	return s.cust, nil
}

func (s *pisoLockStore) GetOperatorBindingGrant(context.Context, store.GetOperatorBindingGrantParams) (bool, error) {
	return s.granted, nil
}

// TestIsolatedProviderHostRefusedAtTheFinalRecheck: the locked recheck of both key modes judges the host of
// the LOCKED revision last (after stale, the grant and the destination), only for a profile-bound run.
func TestIsolatedProviderHostRefusedAtTheFinalRecheck(t *testing.T) {
	for _, mode := range []string{providerKeyModeUser, providerKeyModeOperator} {
		fixture := func() (store.Run, *pisoLockStore) {
			run := pisoIsolatedJob(mode)
			pid := uuid.UUID(run.ModelProviderID.Bytes)
			return run, &pisoLockStore{
				rev: store.GetModelProviderRevisionForOwnerRow{ProviderID: pid, Revision: run.ModelProviderRevision.Int32, Protocol: "anthropic_messages",
					BaseUrl: pvBase, AuthStyle: "bearer", ModelMap: []byte(pvDefaultMap), Engine: harnessClaude},
				key: store.GetProviderBindingKeyByIDRow{ID: uuid.UUID(run.ModelProviderKeySecretID.Bytes), Kind: store.KindAnthropicCompatibleKey,
					ProviderID: pgtype.UUID{Bytes: pid, Valid: true}, EnablementRev: run.ModelProviderKeyRev.Int64},
				op: store.GetOperatorBindingRevisionRow{ProviderID: pid, Revision: run.ModelProviderRevision.Int32, Protocol: "anthropic_messages",
					BaseUrl: pvBase, AuthStyle: "bearer", ModelMap: []byte(pvDefaultMap), Engine: harnessClaude},
				cust:    store.GetOperatorProviderKeyIdentityRow{ID: uuid.UUID(run.ModelProviderKeySecretID.Bytes), KeyRev: run.ModelProviderKeyRev.Int64},
				granted: true,
			}
		}
		binding := func(run store.Run) *ClaimProviderBinding {
			b := &ClaimProviderBinding{ProviderID: uuid.UUID(run.ModelProviderID.Bytes).String(), Revision: run.ModelProviderRevision.Int32, Engine: harnessClaude}
			if mode == providerKeyModeOperator {
				b.KeyMode, b.CustodyID, b.KeyRev = providerKeyModeOperator, uuid.UUID(run.ModelProviderKeySecretID.Bytes), run.ModelProviderKeyRev.Int64
			}
			return b
		}
		check := func(name string, hosts []string, mutate func(*Service, *pisoLockStore, *store.Run), want string) {
			t.Run(mode+"/"+name, func(t *testing.T) {
				run, q := fixture()
				svc := New(&fakeStore{}, newBox(t), pisoParams(hosts...))
				if mutate != nil {
					mutate(svc, q, &run)
				}
				got, err := svc.lockedProviderRefusal(context.Background(), q, run, binding(run))
				if err != nil || got != want {
					t.Fatalf("lockedProviderRefusal = (%q, %v), want %q", got, err, want)
				}
			})
		}
		check("a listed host is intact", []string{pisoLaneHost}, nil, "")
		check("an unlisted host is refused", []string{pisoOther}, nil, holdProviderHostNotAdmittedIsolated)
		check("an empty list refuses every host", nil, nil, holdProviderHostNotAdmittedIsolated)
		check("no egress profile: the host is never judged", nil, func(_ *Service, _ *pisoLockStore, run *store.Run) { run.EgressProfileID = pgtype.UUID{} }, "")
		check("a destination off the allowlist outranks the host", []string{pisoOther}, func(svc *Service, _ *pisoLockStore, _ *store.Run) {
			svc.p.ProviderAllowedBaseURLs = []string{pcOtherURL}
		}, holdProviderDestinationNotAllowed)
		check("the locked revision is on an allowlisted host that is not listed", []string{pisoLaneHost}, func(svc *Service, q *pisoLockStore, _ *store.Run) {
			const moved = "https://other.example.net/anthropic"
			svc.p.ProviderAllowedBaseURLs = append(svc.p.ProviderAllowedBaseURLs, moved)
			q.rev.BaseUrl, q.op.BaseUrl = moved, moved
		}, holdProviderHostNotAdmittedIsolated)
		if mode == providerKeyModeUser {
			check("a rotated key outranks the host", []string{pisoOther}, func(_ *Service, q *pisoLockStore, _ *store.Run) { q.key.EnablementRev++ }, holdProviderBindingStale)
		} else {
			check("a revoked grant outranks the host", []string{pisoOther}, func(_ *Service, q *pisoLockStore, _ *store.Run) { q.granted = false }, holdProviderNotGranted)
			check("a rotated organization key outranks the host", []string{pisoOther}, func(_ *Service, q *pisoLockStore, _ *store.Run) { q.cust.KeyRev++ }, holdProviderBindingStale)
		}
	}
}

// TestProviderBoundIsolatedJobLaneGates: the Go lane gates of assembleClaim around the isolated provider job.
// (The pre-M3 lane worker and its positive control are TestProviderBoundRowsRefuseUnsupportedLanes' isolated
// job case.) An ordinary worker is refused by the lane mismatch backstop and not by the capability, and every
// OTHER profile-bound provider run (an issue, a Codex job) is still refused: only a Claude job is admitted.
func TestProviderBoundIsolatedJobLaneGates(t *testing.T) {
	run := pisoIsolatedJob(providerKeyModeUser)
	full := store.Worker{ProtocolCapabilities: pisoFullCaps, IsolatedLane: true}

	t.Run("an ordinary worker on the same job: the lane mismatch backstop, not the capability", func(t *testing.T) {
		reads := newPisoReads(t, "GetModelProviderRevisionForOwner", "GetProviderBindingKeyByID", "GetUserSecretCiphertextByID")
		svc, _ := pisoUser(t, run, reads, pisoLaneHost)
		ordinary := store.Worker{ProtocolCapabilities: pisoFullCaps}
		if _, err := svc.assembleClaim(context.Background(), ordinary, run); !errors.Is(err, errIsolatedLaneMismatch) {
			t.Fatalf("err = %v, want the lane mismatch", err)
		}
	})
	t.Run("a profile-bound provider ISSUE run is still an unsupported lane", func(t *testing.T) {
		issue := pisoIsolatedJob(providerKeyModeUser)
		issue.Kind = runkind.Issue
		reads := newPisoReads(t, "GetModelProviderRevisionForOwner", "GetProviderBindingKeyByID", "GetUserSecretCiphertextByID")
		svc, _ := pisoUser(t, issue, reads, pisoLaneHost)
		if _, err := svc.assembleClaim(context.Background(), full, issue); !errors.Is(err, ErrProviderLaneUnsupported) {
			t.Fatalf("err = %v, want provider_lane_unsupported", err)
		}
	})
	t.Run("a profile-bound provider Codex job is still an unsupported lane", func(t *testing.T) {
		codex := pisoIsolatedJob(providerKeyModeUser)
		codex.Harness = harnessCodex
		reads := newPisoReads(t, "GetModelProviderRevisionForOwner", "GetProviderBindingKeyByID", "GetUserSecretCiphertextByID")
		svc, _ := pisoUser(t, codex, reads, pisoLaneHost)
		// A Codex run on a profile-bound row is refused by the isolated Codex fence before the lane gate.
		if _, err := svc.assembleClaim(context.Background(), full, codex); !errors.Is(err, errCredentialUnavailable) {
			t.Fatalf("err = %v, want a terminal refusal", err)
		}
	})
}

// ---------------------------------------------------------------------------------------------
// The kept provider binding of an isolated job claim.
// ---------------------------------------------------------------------------------------------

// pisoTx is the transaction isolateClaimKeeping mints the fetch credential in: the snapshot already sits on
// the run row, so the only statements are the credential mint and its reservation release plus the snapshot
// read-back. Any other statement fails the test (and every other pgx.Tx method panics through the nil embed).
type pisoTx struct {
	pgx.Tx
	t        *testing.T
	snapshot []byte
}

func (x *pisoTx) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	if !strings.Contains(sql, "-- name: MintRunFetchCredential") {
		x.t.Errorf("unexpected Exec: %.60s", sql)
	}
	return pgconn.NewCommandTag("UPDATE 1"), nil
}

func (x *pisoTx) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	switch {
	case strings.Contains(sql, "-- name: GetRunEgressSnapshot"):
		return pisoRow{val: x.snapshot}
	case strings.Contains(sql, "-- name: ReleasePriorGenerationFetchReservations"):
		return pisoRow{val: int64(0)}
	}
	x.t.Errorf("unexpected QueryRow: %.60s", sql)
	return pisoRow{}
}

func (x *pisoTx) Commit(context.Context) error   { return nil }
func (x *pisoTx) Rollback(context.Context) error { return nil }

type pisoRow struct{ val any }

func (r pisoRow) Scan(dest ...any) error {
	switch d := dest[0].(type) {
	case *[]byte:
		*d = r.val.([]byte)
	case *int64:
		*d = r.val.(int64)
	}
	return nil
}

type pisoBeginner struct{ tx *pisoTx }

func (b pisoBeginner) Begin(context.Context) (pgx.Tx, error) { return b.tx, nil }

// TestIsolatedJobClaimKeepsOnlyTheProviderBinding: isolateClaimKeeping re-attaches the saved provider
// binding of a provider-bound JOB (the one caller that passes keepProductSkills) and nothing else the strip
// cleared; every other claim keeps no provider, and stripForIsolation itself still clears it.
//
// MUTATION CHECK: dropping the re-attach in isolateClaimKeeping turns the first subtest red (and the claim
// would fail provider_binding_stale at the final recheck).
func TestIsolatedJobClaimKeepsOnlyTheProviderBinding(t *testing.T) {
	snapshot, err := json.Marshal(fetchctl.Snapshot{Profile: "docs", Entries: []string{"docs.example.com"}})
	if err != nil {
		t.Fatal(err)
	}
	// Runtime-assembled, prefixless synthetic credentials: nothing here is shaped like a provider token.
	secret := func(label string) string { return "synthetic-" + label + "-" + uuid.NewString() }
	build := func() *ClaimPayload {
		return &ClaimPayload{
			Repo: ClaimRepo{ID: "r", URL: "u", CloneURL: "c"},
			Secrets: ClaimSecrets{
				ForgeUsername: secret("forge-user"), ForgePAT: secret("forge-pat"), Codex: &ClaimCodexSecrets{},
				RunEnv:       []ClaimRunEnvVar{{Name: "SYNTHETIC_VAR", Value: secret("run-env"), Secret: true}},
				RunEnvRedact: []ClaimRunEnvRedact{{Name: "SYNTHETIC_OLD_VAR", Value: secret("run-env-old")}},
				Provider:     &ClaimProviderBinding{ProviderID: uuid.NewString(), Revision: 1, Engine: harnessClaude, Credential: secret("gateway-key")},
			},
			Skills: []ClaimSkill{{Name: "product-skill"}}, SkillsDropped: []ClaimSkillDrop{},
		}
	}
	runOf := func(kind string, providerBound bool) store.Run {
		run := store.Run{ID: uuid.New(), Kind: kind, Harness: harnessClaude, ClaimGeneration: 2,
			EgressProfileID: pgtype.UUID{Bytes: uuid.New(), Valid: true}, EgressSnapshot: snapshot}
		if providerBound {
			run.ModelProviderID = pgtype.UUID{Bytes: uuid.New(), Valid: true}
		}
		return run
	}
	svcFor := func() *Service {
		s := New(&fakeStore{}, newBox(t), testParams())
		s.txBeginner = pisoBeginner{tx: &pisoTx{t: t, snapshot: snapshot}}
		return s
	}

	t.Run("an isolated provider job keeps secrets.provider and nothing else of the strip", func(t *testing.T) {
		in := build()
		want := in.Secrets.Provider
		if err := svcFor().isolateClaimKeeping(context.Background(), runOf(runkind.Job, true), in, true); err != nil {
			t.Fatal(err)
		}
		if in.Secrets.Provider != want || in.Secrets.Provider.Credential == "" {
			t.Fatalf("secrets.provider = %+v, want the binding the job claim carried", in.Secrets.Provider)
		}
		// The fixture seeds every secret the strip clears (forge username and PAT, the Codex block, the run
		// environment and its redaction set), so the whole struct must end as the provider binding alone. It
		// seeds no AnthropicOAuthToken and no ForgeFetchPAT on purpose: assembleJobClaim builds a provider
		// job's secrets with only the provider binding, so neither is ever present on such a claim, and
		// stripForIsolation never clears the Anthropic token (the vendor subtest below pins that).
		if !reflect.DeepEqual(in.Secrets, ClaimSecrets{Provider: want}) {
			t.Fatalf("secrets = %+v, want only the provider binding", in.Secrets)
		}
		if !reflect.DeepEqual(in.Repo, ClaimRepo{}) || len(in.Agents) != 0 {
			t.Fatalf("repo %+v agents %v, want none", in.Repo, in.Agents)
		}
		if len(in.Skills) != 1 || in.IsolatedFetch == nil || in.IsolatedFetch.Profile != "docs" {
			t.Fatalf("skills %v isolated_fetch %+v, want the product skills and the fetch grant", in.Skills, in.IsolatedFetch)
		}
		raw, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		for _, leak := range []string{"synthetic-forge-pat", "synthetic-forge-user", "synthetic-run-env", `"codex"`, `"run_env"`, `"clone_url":"c"`} {
			if strings.Contains(string(raw), leak) {
				t.Errorf("the isolated provider job claim still carries %s", leak)
			}
		}
		if !strings.Contains(string(raw), `"provider":{`) {
			t.Error("the isolated provider job claim lost its provider object on the wire")
		}
	})
	t.Run("a non-job isolated claim carries no provider", func(t *testing.T) {
		in := build()
		if err := svcFor().isolateClaim(context.Background(), runOf(runkind.Issue, true), in); err != nil {
			t.Fatal(err)
		}
		if in.Secrets.Provider != nil {
			t.Fatalf("secrets.provider = %+v, want nil: only a job is admitted to the lane with a binding", in.Secrets.Provider)
		}
	})
	t.Run("the job path with an unbound row keeps no provider", func(t *testing.T) {
		in := build()
		if err := svcFor().isolateClaimKeeping(context.Background(), runOf(runkind.Job, false), in, true); err != nil {
			t.Fatal(err)
		}
		if in.Secrets.Provider != nil {
			t.Fatalf("secrets.provider = %+v, want nil: a payload binding on an unbound row is never kept", in.Secrets.Provider)
		}
	})
	t.Run("a vendor isolated job is unchanged: no provider, the strip as before", func(t *testing.T) {
		in := &ClaimPayload{Secrets: ClaimSecrets{AnthropicOAuthToken: secret("vendor-token"), ForgePAT: secret("forge-pat")}}
		if err := svcFor().isolateClaimKeeping(context.Background(), runOf(runkind.Job, false), in, true); err != nil {
			t.Fatal(err)
		}
		if in.Secrets.Provider != nil || in.Secrets.ForgePAT != "" || in.Secrets.AnthropicOAuthToken == "" {
			t.Fatalf("secrets = %+v, want the vendor token kept and the forge PAT stripped", in.Secrets)
		}
	})
	t.Run("stripForIsolation itself still clears the provider", func(t *testing.T) {
		in := build()
		stripForIsolation(in)
		if in.Secrets.Provider != nil {
			t.Fatalf("stripForIsolation kept secrets.provider = %+v", in.Secrets.Provider)
		}
	})
}
