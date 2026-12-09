package workersvc

import (
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// codex_operator_provider_chat_job_livedb_test.go is PRD #5028 M2 (m3) against a real Postgres: the two lanes an
// organization-funded Codex source must never reach. A Codex job is a data error (a job is Claude-only), so a
// Codex job create under a Codex organization source is refused provider_lane_unsupported whether the owner is
// still granted or not, and the production job entry point under the same source makes a vendor Claude job. A
// Codex chat has no executor: a chat bound operator_key to a Codex definition is claimed by neither the run lane
// nor the chat lane, and the assembly of one refuses before the sealed key is read. Both are the Codex twins of
// the Claude cells of TestOperatorNoBypassJudgeAndJobLanesLiveDB and TestOperatorGrantedClaimDeliversOrgKeyLiveDB
// (operator_provider_claim_livedb_test.go), for a named grant and for all-users alone. Skipped unless
// UZI_TEST_DATABASE_URL points at a throwaway Postgres; run via ./e2e/run-store-it.sh. Every test name ends
// LiveDB.

// TestCodexOperatorJobLaneIsUnsupportedLiveDB: createRunAtomic for the explicit Codex harness in the job lane is
// refused provider_lane_unsupported while the owner selects a Codex organization source (the source rung never
// admits a Codex job), before the source's grant is read: a revoked owner gets the same lane refusal, never
// provider_source_unusable and never a vendor Codex job. No run is inserted and the sealed key is never read.
// Control: the production job entry point (an explicit Claude pin) under the same selection creates a vendor
// Claude job that carries no organization binding.
func TestCodexOperatorJobLaneIsUnsupportedLiveDB(t *testing.T) {
	for _, admission := range codexAdmissions {
		t.Run(admission, func(t *testing.T) {
			f := newCodexKindFix(t, admission)
			before := f.env.countRunsForUser(t, f.userID)
			inserts := 0
			codexJob := func() error {
				_, _, err := f.svc.createRunAtomic(f.env.ctx, f.userID, h(HarnessCodex), func(*store.Queries, resolvedHarness) (store.Run, error) {
					inserts++
					return store.Run{}, errors.New("a refused Codex job reached its insert")
				}, harnessCreationOrigin{JobLane: true})
				return err
			}
			for _, phase := range []string{"granted", "revoked"} {
				if phase == "revoked" {
					f.d.unadmit(admission)
				}
				err := codexJob()
				if !errors.Is(err, ErrProviderLaneUnsupported) || isUnusable(err, SourceUnusableNotGranted) {
					t.Fatalf("Codex job create under a %s Codex organization source: err = %v, want provider_lane_unsupported", phase, err)
				}
			}
			if inserts != 0 || f.env.countRunsForUser(t, f.userID) != before {
				t.Fatalf("a refused Codex job left %d insert attempt(s) and %d run(s)", inserts, f.env.countRunsForUser(t, f.userID)-before)
			}
			if n := sinkReads(f.trace); n != 0 {
				t.Fatalf("sealed-key reads = %d, want zero", n)
			}

			// Control: the job entry point pins Claude, so a Codex organization selection does not touch it.
			f.d.admit(admission)
			view, err := f.svc.CreateJobRun(f.env.ctx, jobReq(cliCaller(f.userID)))
			if err != nil {
				t.Fatalf("control: CreateJobRun under a Codex organization source: %v", err)
			}
			job := mustRun(t, f.env, view.ID)
			if job.Kind != "job" || job.Harness != harnessClaude || bindingOfRun(job) != (bindingParams{}) || job.ModelProviderKeyMode.Valid {
				t.Fatalf("control job = kind %s harness %s binding %+v, want a vendor Claude job with no organization binding", job.Kind, job.Harness, bindingOfRun(job))
			}
		})
	}
}

// codexChatRun seeds a queued chat bound operator_key to the fixture's Codex organization definition: a shape no
// creation path makes (a chat is always Claude), which is what makes the claim exclusions the only guard.
func (f *opClaim) codexChatRun(t *testing.T) store.Run {
	t.Helper()
	id := uuid.New()
	f.env.exec(`INSERT INTO runs (id, user_id, kind, issue_title, issue_description, title, trigger_source, harness, status,
	    model_provider_id, model_provider_revision, model_provider_key_mode, model_provider_key_secret_id, model_provider_key_rev)
	    VALUES ($1, $2, 'chat', 'hi', 'hi', 'hi', 'chat', 'codex', 'queued', $3, 1, 'operator_key', $4, $5)`,
		id, f.userID, f.d.op, f.d.custody, f.d.custRev)
	return mustRun(t, f.env, id)
}

// TestCodexOperatorChatIsNeverClaimedLiveDB: a Codex chat bound operator_key to a granted organization definition
// is claimed by neither lane: ClaimRun excludes every chat and ClaimChatRun every Codex-indicating row, so both
// polls come back idle with the chat still queued, no hold, no claim generation and zero sealed-key reads. The
// assembly belts hold where the SQL does not reach: assembleClaim refuses it as errProviderLaneClaimRefused and
// assembleChatClaim as a terminal credential_unavailable, each before the key is read.
func TestCodexOperatorChatIsNeverClaimedLiveDB(t *testing.T) {
	for _, admission := range codexAdmissions {
		t.Run(admission, func(t *testing.T) {
			f := newCodexKindFix(t, admission)
			chat := f.codexChatRun(t)

			if p, err := f.claim(t); err != nil || p != nil {
				t.Fatalf("Claim (run lane) = (delivered %t, %v), want an idle claim", p != nil, err)
			}
			if p, err := f.claimChat(t); err != nil || p != nil {
				t.Fatalf("ClaimChat = (delivered %t, %v), want an idle claim", p != nil, err)
			}
			if r := mustRun(t, f.env, chat.ID); r.Status != "queued" || r.HoldReason.Valid || r.ClaimGeneration != 0 || r.WorkerID.Valid || r.ClaimedAt.Valid {
				t.Fatalf("chat after the polls: status=%s hold=%v claim_generation=%d claimed_at=%v, want queued and untouched", r.Status, r.HoldReason, r.ClaimGeneration, r.ClaimedAt)
			}

			wkr := f.worker(t)
			if _, err := f.svc.assembleClaim(f.env.ctx, wkr, chat); !errors.Is(err, errProviderLaneClaimRefused) {
				t.Fatalf("assembleClaim of a Codex organization chat = %v, want errProviderLaneClaimRefused", err)
			}
			if _, err := f.svc.assembleChatClaim(f.env.ctx, wkr, chat); !errors.Is(err, errCredentialUnavailable) {
				t.Fatalf("assembleChatClaim of a Codex organization chat = %v, want a terminal credential_unavailable refusal", err)
			}
			if n := sinkReads(f.trace); n != 0 {
				t.Fatalf("sealed-key reads = %d, want zero opens", n)
			}
			wantNoFallback(t, f.trace)
			f.wantNoVendorWrites(t, mustRun(t, f.env, chat.ID))
		})
	}
}
