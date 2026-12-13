package workersvc

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/providers"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRD #4320 module 5: the builder refuses a payload carrying a provider binding together with a
// vendor credential, and a vendor payload never emits a `provider` key.
func TestAssertClaimSecretsExclusive(t *testing.T) {
	binding := &ClaimProviderBinding{ProviderID: uuid.NewString(), Credential: "k"}
	for name, tc := range map[string]struct {
		s       ClaimSecrets
		wantErr bool
	}{
		"provider only":                {ClaimSecrets{Provider: binding}, false},
		"vendor only":                  {ClaimSecrets{AnthropicOAuthToken: "t"}, false},
		"provider and anthropic token": {ClaimSecrets{Provider: binding, AnthropicOAuthToken: "t"}, true},
		"provider and codex":           {ClaimSecrets{Provider: binding, Codex: &ClaimCodexSecrets{}}, true},
	} {
		if err := assertClaimSecretsExclusive(tc.s); (err != nil) != tc.wantErr {
			t.Errorf("%s: err = %v, wantErr %v", name, err, tc.wantErr)
		}
	}
	raw, err := json.Marshal(ClaimSecrets{ForgePAT: "p", AnthropicOAuthToken: "t"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "provider") {
		t.Fatalf("a vendor claim's secrets carry a provider key: %s", raw)
	}
	chat, _ := json.Marshal(ChatClaimSecrets{AnthropicOAuthToken: "t"})
	if string(chat) != `{"anthropic_oauth_token":"t"}` {
		t.Fatalf("vendor chat secrets = %s", chat)
	}
	pchat, _ := json.Marshal(ChatClaimSecrets{Provider: binding})
	if !strings.HasPrefix(string(pchat), `{"anthropic_oauth_token":"","provider":{`) {
		t.Fatalf("provider chat secrets = %s", pchat)
	}
}

// providerWireKeys are the keys of the `provider` object a worker receives: the same eight for a
// per-user-key and an organization-funded (operator_key) binding.
var providerWireKeys = []string{"auth_style", "base_url", "credential", "engine", "model_map", "protocol", "provider_id", "revision"}

// wantUserKeyWireShape asserts the JSON a worker receives for a provider binding carries exactly the
// per-user-key keys, with the credential delivered under `credential`, and none of the internal opened
// facts (key mode, custody id, key_rev), by name or by value.
func wantUserKeyWireShape(t *testing.T, b *ClaimProviderBinding, custody uuid.UUID) {
	t.Helper()
	if b == nil {
		t.Fatal("no provider binding to serialize")
	}
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keys); err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(keys))
	for k := range keys {
		got = append(got, k)
	}
	sort.Strings(got)
	if strings.Join(got, ",") != strings.Join(providerWireKeys, ",") {
		t.Fatalf("provider object keys = %v, want %v", got, providerWireKeys)
	}
	var cred string
	if err := json.Unmarshal(keys["credential"], &cred); err != nil || cred != b.Credential || cred == "" {
		t.Fatalf("the wire credential does not carry the binding's credential (err %v)", err)
	}
	for _, internal := range []string{"custody_id", "key_rev", "key_mode", "KeyMode", "CustodyID", "KeyRev"} {
		if strings.Contains(string(raw), internal) {
			t.Fatalf("the internal opened fact %q reached the wire", internal)
		}
	}
	if custody != uuid.Nil && strings.Contains(string(raw), custody.String()) {
		t.Fatal("the custody id reached the wire")
	}
}

// PRD #4540 M2 (zero vendor and worker release): the claim an operator-bound run delivers is, byte for
// byte, the claim a per-user-key run delivers for the same destination and credential. The opened facts
// ride on ClaimProviderBinding as json:"-" fields the finisher reads and the worker never sees, so a
// released worker needs no change. Checked on every payload shape that carries the binding (the run lane
// and the chat lane) with the full encoded payload, not the binding alone.
//
// PRD #5028 M2 runs it for both engines: an organization-funded Codex binding (openai_responses, a
// "default" model-map slot) is the per-user-key Codex shape too, with no mode, custody id or key_rev on the
// wire. Only the Claude engine has a chat lane (a Codex chat is never claimed, TestCodexOperatorChatIsNeverClaimedLiveDB),
// so the Codex case encodes the run lane alone; the Claude case is the original assertions unchanged.
func TestOperatorClaimWireShapeIsTheUserKeyShape(t *testing.T) {
	for _, eng := range []struct {
		name, engine, protocol, alias, model string
		chat                                 bool
	}{
		{"claude", "claude", "anthropic_messages", "haiku", "corp-haiku", true},
		{"codex", "codex", "openai_responses", "default", "gateway-default", false},
	} {
		t.Run(eng.name, func(t *testing.T) {
			custody := uuid.New()
			mk := func(operator bool) *ClaimProviderBinding {
				b := &ClaimProviderBinding{
					ProviderID: "11111111-1111-4111-8111-111111111111", Revision: 3, Engine: eng.engine, Protocol: eng.protocol,
					BaseURL: "https://gw.example.com/anthropic", AuthStyle: "bearer", Credential: "gw-" + "wire-shape-credential",
					ModelMap: providers.ModelMap{eng.alias: {Model: eng.model}},
				}
				if operator {
					b.KeyMode, b.CustodyID, b.KeyRev = providerKeyModeOperator, custody, 7
				}
				return b
			}
			run := func(b *ClaimProviderBinding) []byte {
				raw, err := json.Marshal(ClaimPayload{RunID: "r1", Secrets: ClaimSecrets{ForgeUsername: "bot", ForgePAT: "p", Provider: b}})
				if err != nil {
					t.Fatal(err)
				}
				return raw
			}
			chat := func(b *ClaimProviderBinding) []byte {
				raw, err := json.Marshal(ChatClaimPayload{RunID: "c1", Secrets: ChatClaimSecrets{Provider: b}})
				if err != nil {
					t.Fatal(err)
				}
				return raw
			}
			lanes := map[string]func(*ClaimProviderBinding) []byte{"run lane": run}
			wantSecretKeys := map[string][]string{"run lane": {"anthropic_oauth_token", "forge_pat", "forge_username", "provider"}}
			if eng.chat {
				lanes["chat lane"] = chat
				wantSecretKeys["chat lane"] = []string{"anthropic_oauth_token", "provider"}
			}
			for name, enc := range lanes {
				user, org := enc(mk(false)), enc(mk(true))
				if string(user) != string(org) {
					t.Errorf("%s: the operator-bound payload differs from the per-user-key payload:\n user %s\n org  %s", name, user, org)
				}
				if !strings.Contains(string(org), `"credential":"gw-wire-shape-credential"`) {
					t.Errorf("%s: the organization credential is not delivered under `credential`", name)
				}
				if !strings.Contains(string(org), `"engine":"`+eng.engine+`"`) || !strings.Contains(string(org), `"protocol":"`+eng.protocol+`"`) {
					t.Errorf("%s: the %s binding does not carry its own engine and protocol: %s", name, eng.engine, org)
				}
				for _, internal := range []string{"custody_id", "key_rev", "key_mode", custody.String()} {
					if strings.Contains(string(org), internal) {
						t.Errorf("%s: %q reached the wire of an operator-bound payload", name, internal)
					}
				}
			}
			wantUserKeyWireShape(t, mk(true), custody)
			wantUserKeyWireShape(t, mk(false), uuid.Nil)
			// Zero vendor release: the operator-bound payload's secrets object carries no vendor credential. The
			// Anthropic token is the empty string and there is no codex or run_env key, so the secrets key set is
			// exactly the forge pair (run lane only), the empty token and the provider object.
			for name, enc := range lanes {
				var payload struct {
					Secrets map[string]json.RawMessage `json:"secrets"`
				}
				if err := json.Unmarshal(enc(mk(true)), &payload); err != nil {
					t.Fatal(err)
				}
				got := make([]string, 0, len(payload.Secrets))
				for k := range payload.Secrets {
					got = append(got, k)
				}
				sort.Strings(got)
				if strings.Join(got, ",") != strings.Join(wantSecretKeys[name], ",") {
					t.Errorf("%s: operator-bound secrets keys = %v, want %v", name, got, wantSecretKeys[name])
				}
				if tok := string(payload.Secrets["anthropic_oauth_token"]); tok != `""` {
					t.Errorf("%s: anthropic_oauth_token = %s, want the empty string (no vendor release)", name, tok)
				}
			}
		})
	}
}

func providerBoundRow(kind string) store.Run {
	return store.Run{
		ID: uuid.New(), UserID: uuid.New(), Kind: kind, Harness: "claude", Status: "claimed",
		ModelProviderID:          pgtype.UUID{Bytes: uuid.New(), Valid: true},
		ModelProviderRevision:    pgtype.Int4{Int32: 1, Valid: true},
		ModelProviderKeyMode:     pgtype.Text{String: "user_key", Valid: true},
		ModelProviderKeySecretID: pgtype.UUID{Bytes: uuid.New(), Valid: true},
		ModelProviderKeyRev:      pgtype.Int8{Int64: 1, Valid: true},
	}
}

// Unsupported lanes (an isolated profile-bound run that is not a job, a Codex-bound job) refuse a
// provider-bound row with provider_lane_unsupported before anything is opened: the store is a
// nil-embedding fake, so any credential read would panic. A profile-bound provider JOB is a supported lane
// since PRD #4322 M3: only its worker capability refuses it, which the isolated-job case below pins with a
// counting store. The judge and job rows are refused here too, but only because the zero
// Worker lacks claude_provider_v1 / claude_provider_judge_v1 / claude_provider_job_v1 (a Claude judge is
// provider-bound since PRD #4322 M1a and a Claude job since M1b, which the worker-capability backstop in
// front of the vault open refuses); a Codex-bound judge is likewise refused only for a missing capability
// (PRD #4574 M1), while a Codex-bound job is the one refused as an unsupported lane (its worker below
// advertises every Claude capability). A provider-bound cross-check checker is not in this table at all:
// it is a supported lane since PRD #4322 M2 (Claude) and PRD #4574 M2 (Codex), so a zero Worker would
// refuse it only on the missing checker capability, which says nothing about the lane;
// TestAssembleClaimProviderCrossCheckLane owns that lane, with the capable-worker control.
func TestProviderBoundRowsRefuseUnsupportedLanes(t *testing.T) {
	svc := New(&fakeStore{}, newBox(t), testParams())
	for _, kind := range []string{runkind.Judge, runkind.Job} {
		_, err := svc.assembleClaim(context.Background(), store.Worker{}, providerBoundRow(kind))
		if !errors.Is(err, ErrProviderLaneUnsupported) || !errors.Is(err, errCredentialUnavailable) {
			t.Errorf("%s: err = %v, want terminal provider_lane_unsupported", kind, err)
		}
	}
	// A Codex-bound job is refused as an unsupported lane whatever the worker advertises: the worker
	// below advertises every Claude and Codex capability, so the capability check cannot be what
	// refuses it (were the lane restriction removed, the claim would proceed to the nil store and panic).
	allCaps := store.Worker{ProtocolCapabilities: []string{
		capability.ClaudeProviderV1, capability.ClaudeProviderJudgeV1, capability.ClaudeProviderJobV1,
		capability.CodexProviderV1, capability.CodexHarnessV1, capability.CodexRuntimeV2, capability.CodexRuntimeV3, capability.CodexRuntimeV4, capability.CodexProviderJudgeV1,
	}}
	codexJob := providerBoundRow(runkind.Job)
	codexJob.Harness = harnessCodex
	if _, err := svc.assembleClaim(context.Background(), allCaps, codexJob); !errors.Is(err, ErrProviderLaneUnsupported) || !errors.Is(err, errCredentialUnavailable) {
		t.Errorf("codex-bound job: err = %v, want terminal provider_lane_unsupported", err)
	}
	// A Codex-bound judge is supported; this worker advertises no Codex capability, so that alone refuses it.
	allClaude := store.Worker{ProtocolCapabilities: []string{capability.ClaudeProviderV1, capability.ClaudeProviderJudgeV1, capability.ClaudeProviderJobV1}}
	codexJudge := providerBoundRow(runkind.Judge)
	codexJudge.Harness = harnessCodex
	if _, err := svc.assembleClaim(context.Background(), allClaude, codexJudge); !errors.Is(err, ErrProviderLaneUnsupported) || !errors.Is(err, errCredentialUnavailable) {
		t.Errorf("codex-bound judge: err = %v, want terminal provider_lane_unsupported", err)
	}
	iso := providerBoundRow(runkind.Issue)
	iso.EgressProfileID = pgtype.UUID{Bytes: uuid.New(), Valid: true}
	if _, err := svc.assembleClaim(context.Background(), store.Worker{IsolatedLane: true}, iso); !errors.Is(err, ErrProviderLaneUnsupported) {
		t.Errorf("isolated: err = %v, want provider_lane_unsupported", err)
	}
	// A profile-bound provider JOB is admitted on the isolated lane since PRD #4322 M3, but only for a lane worker
	// advertising claude_provider_isolated_v1. The old-capability fixture is the job-relevant subset of the
	// pre-M3 lane job worker (job_runner_v1, job_files_v1, claude_provider_v1, claude_provider_job_v1,
	// isolated_fetch_v1, isolated_job_v1, lane marker set) minus ONLY the new capability: it is refused
	// terminally against a counting store that fails the test on any provider read, on the vault's ciphertext
	// read and on the job-lane write that precedes the binding reads (ClearJobResultForRun), so nothing was
	// read, written or opened: assembleClaim's own capability backstop refuses it, not the later check inside
	// assembleProviderBinding. The fully capable lane worker is the positive control: it passes the same
	// lane gates and reaches the job-lane write and the provider reads (its host is listed), so the zero above
	// is the capability term's doing and not a fake that counts nothing.
	isoJob := pisoIsolatedJob(providerKeyModeUser)
	oldReads := newPisoReads(t, "ClearJobResultForRun", "GetModelProviderRevisionForOwner", "GetProviderBindingKeyByID", "GetUserSecretCiphertextByID")
	oldSvc, _ := pisoUser(t, isoJob, oldReads, pisoLaneHost)
	oldLane := store.Worker{ProtocolCapabilities: pisoOldLaneCaps, IsolatedLane: true}
	if _, err := oldSvc.assembleClaim(context.Background(), oldLane, isoJob); !errors.Is(err, ErrProviderLaneUnsupported) || !errors.Is(err, errCredentialUnavailable) {
		t.Errorf("isolated job on the pre-M3 lane worker: err = %v, want terminal provider_lane_unsupported", err)
	}
	if len(oldReads.counts) != 0 {
		t.Errorf("isolated job on the pre-M3 lane worker: store reads = %v, want zero reads and zero opens", oldReads.counts)
	}
	fullReads := newPisoReads(t)
	fullSvc, _ := pisoUser(t, isoJob, fullReads, pisoLaneHost)
	fullLane := store.Worker{ProtocolCapabilities: pisoFullCaps, IsolatedLane: true}
	if _, err := fullSvc.assembleClaim(context.Background(), fullLane, isoJob); errors.Is(err, ErrProviderLaneUnsupported) || errors.Is(err, errIsolatedLaneMismatch) || errors.Is(err, errIsolatedClaimRefused) {
		t.Errorf("isolated job on a fully capable lane worker: err = %v, want it past every lane gate", err)
	}
	if fullReads.counts["ClearJobResultForRun"] != 1 || fullReads.counts["GetModelProviderRevisionForOwner"] == 0 {
		t.Errorf("isolated job on a fully capable lane worker: reads = %v, want the job-lane write and the provider reads the control exists to reach", fullReads.counts)
	}
	// The lane assemblers themselves refuse too (defence in depth for a direct call).
	if _, err := svc.assembleJudgeClaim(context.Background(), store.Worker{}, providerBoundRow(runkind.Judge)); !errors.Is(err, ErrProviderLaneUnsupported) {
		t.Errorf("assembleJudgeClaim: err = %v", err)
	}
	// The job assembler no longer refuses a provider-bound row outright: it claims against the frozen
	// binding, so a worker without claude_provider_v1 or claude_provider_job_v1 is what refuses, before
	// any binding read or vault open (the store would panic on one).
	jobSvc := New(&roleLaneStore{fakeStore: &fakeStore{}}, newBox(t), testParams())
	for _, caps := range [][]string{nil, {capability.ClaudeProviderV1}, {capability.ClaudeProviderJobV1}} {
		_, err := jobSvc.assembleJobClaim(context.Background(), store.Worker{ProtocolCapabilities: caps}, providerBoundRow(runkind.Job))
		if !errors.Is(err, ErrProviderLaneUnsupported) || !errors.Is(err, errCredentialUnavailable) {
			t.Errorf("assembleJobClaim caps %v: err = %v, want terminal provider_lane_unsupported", caps, err)
		}
	}
	if _, err := jobSvc.assembleJobClaim(context.Background(), allClaude, codexJob); !errors.Is(err, errCredentialUnavailable) {
		t.Errorf("assembleJobClaim codex: err = %v, want errCredentialUnavailable", err)
	}
	if singleFamilyCheckerCustody(string(HarnessClaude), &ClaimPayload{Secrets: ClaimSecrets{AnthropicOAuthToken: "t", Provider: &ClaimProviderBinding{Engine: harnessClaude}}}) {
		t.Error("a Claude checker child holding both an Anthropic token and a provider binding passed the custody rule")
	}
}

// A Codex provider judge needs codex_provider_judge_v1 on top of the Codex provider trio and
// codex_provider_v1 (PRD #4574 M1); an ordinary Codex provider run does not.
func TestWorkerSupportsProviderCodexJudge(t *testing.T) {
	base := []string{capability.CodexProviderV1, capability.CodexHarnessV1, capability.CodexRuntimeV2, capability.CodexRuntimeV3, capability.CodexRuntimeV4}
	withJudge := append(append([]string{}, base...), capability.CodexProviderJudgeV1)
	onlyJudge := []string{capability.CodexProviderJudgeV1}
	for _, tc := range []struct {
		name string
		caps []string
		kind string
		want bool
	}{
		{"full trio without the judge capability, judge", base, runkind.Judge, false},
		{"full trio without the judge capability, issue", base, runkind.Issue, true},
		{"full trio with the judge capability, judge", withJudge, runkind.Judge, true},
		{"full trio with the judge capability, issue", withJudge, runkind.Issue, true},
		{"judge capability alone, judge", onlyJudge, runkind.Judge, false},
		{"no capabilities, judge", nil, runkind.Judge, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := workerSupportsProvider(store.Worker{ProtocolCapabilities: tc.caps}, harnessCodex, tc.kind, providerKeyModeUser, false); got != tc.want {
				t.Fatalf("workerSupportsProvider(codex, %s) = %t, want %t", tc.kind, got, tc.want)
			}
		})
	}
}

// The Go backstop in assembleClaim: a provider-bound Codex judge reaches the capability check (no
// longer refused by kind) and a worker without codex_provider_judge_v1 is refused terminally
// before any credential read (the store is a nil-embedding fake, so a read would panic).
func TestProviderBoundCodexJudgeRefusedWithoutJudgeCapability(t *testing.T) {
	svc := New(&fakeStore{}, newBox(t), testParams())
	run := providerBoundRow(runkind.Judge)
	run.Harness = harnessCodex
	wkr := store.Worker{ProtocolCapabilities: []string{capability.CodexProviderV1, capability.CodexHarnessV1, capability.CodexRuntimeV2, capability.CodexRuntimeV3, capability.CodexRuntimeV4}}
	if _, err := svc.assembleClaim(context.Background(), wkr, run); !errors.Is(err, ErrProviderLaneUnsupported) || !errors.Is(err, errCredentialUnavailable) {
		t.Fatalf("err = %v, want terminal provider_lane_unsupported", err)
	}
}

// A store that cannot read provider bindings fails a provider-bound claim closed.
func TestProviderBoundClaimFailsClosedWithoutBindingReader(t *testing.T) {
	svc := New(&fakeStore{}, newBox(t), testParams())
	_, err := svc.assembleProviderBinding(context.Background(), store.Worker{ProtocolCapabilities: []string{capability.ClaudeProviderV1}}, providerBoundRow(runkind.Issue))
	if !errors.Is(err, errCredentialUnavailable) {
		t.Fatalf("err = %v, want errCredentialUnavailable", err)
	}
}

// bindingReadSpy fails the test on any provider binding read; every other store method is the
// nil-embedding fake's, which panics, so a vault open would fail loudly too.
type bindingReadSpy struct {
	*fakeStore
	t *testing.T
}

func (s bindingReadSpy) GetModelProviderRevisionForOwner(context.Context, store.GetModelProviderRevisionForOwnerParams) (store.GetModelProviderRevisionForOwnerRow, error) {
	s.t.Error("the provider revision was read for a worker without claude_provider_v1")
	return store.GetModelProviderRevisionForOwnerRow{}, errors.New("unexpected read")
}

func (s bindingReadSpy) GetProviderBindingKeyByID(context.Context, store.GetProviderBindingKeyByIDParams) (store.GetProviderBindingKeyByIDRow, error) {
	s.t.Error("the provider key row was read for a worker without claude_provider_v1")
	return store.GetProviderBindingKeyByIDRow{}, errors.New("unexpected read")
}

// A provider-bound run assembled for a worker that did not report claude_provider_v1 is refused
// terminally before the binding is read or the key is opened, on the run lane (issue) and the chat
// lane: a Go-side backstop to the SQL claim clauses.
func TestProviderBoundAssemblyRefusesAWorkerWithoutTheCapability(t *testing.T) {
	svc := New(bindingReadSpy{fakeStore: &fakeStore{}, t: t}, newBox(t), testParams())
	for _, caps := range [][]string{nil, {}, {capability.CrossCheckGatedV1, capability.RecoveryArchiveV1}} {
		wkr := store.Worker{ID: uuid.New(), ProtocolCapabilities: caps}
		run := providerBoundRow(runkind.Issue)
		wkr.UserID = run.UserID
		if _, err := svc.assembleProviderBinding(context.Background(), wkr, run); !errors.Is(err, ErrProviderLaneUnsupported) || !errors.Is(err, errCredentialUnavailable) {
			t.Errorf("caps %v: assembleProviderBinding err = %v, want terminal provider_lane_unsupported", caps, err)
		}
		chat := providerBoundRow(runkind.Chat)
		if _, err := svc.assembleChatClaim(context.Background(), wkr, chat); !errors.Is(err, ErrProviderLaneUnsupported) {
			t.Errorf("caps %v: assembleChatClaim err = %v", caps, err)
		}
	}
}
