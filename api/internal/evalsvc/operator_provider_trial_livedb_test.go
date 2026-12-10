package evalsvc

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// operator_provider_trial_livedb_test.go is issue #4900's eval freeze and trial admission of an
// organization-funded (operator_key) candidate against a real Postgres, through Create, Confirm and
// Advance. The oracles are the stored candidate and run rows, the statement trace (its arguments included), a
// second connection's view of uncommitted work, and pg_stat_activity for a call that waits on a lock. Run it
// via ./e2e/run-store-it.sh.

type opResult struct {
	view View
	err  error
}

func (s *opScenario) confirmAsync(ctx context.Context, svc *Service, draft View) <-chan opResult {
	done := make(chan opResult, 1)
	go func() {
		view, err := s.confirm(ctx, svc, draft)
		done <- opResult{view, err}
	}()
	return done
}

func (s *opScenario) advanceAsync(ctx context.Context, svc *Service, evalID uuid.UUID) <-chan error {
	done := make(chan error, 1)
	go func() { done <- svc.Advance(ctx, s.owner, evalID) }()
	return done
}

func opWait[T any](t *testing.T, done <-chan T) T {
	t.Helper()
	select {
	case v := <-done:
		return v
	case <-time.After(30 * time.Second):
		t.Fatal("the call did not return")
		var zero T
		return zero
	}
}

// wantPending asserts the call has not returned.
func opWantPending[T any](t *testing.T, done <-chan T, why string) {
	t.Helper()
	select {
	case <-done:
		t.Fatalf("the call returned %s", why)
	default:
	}
}

// wantSeen asserts what a second connection (a plain pool, with a deadline) sees of the eval while the call
// under test is paused: runs of the owner, trials linked to a run, and the eval's status.
func (s *opScenario) wantSeen(t *testing.T, evalID uuid.UUID, runs, links int, status string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	var gotRuns, gotLinks int
	var gotStatus string
	if err := s.env.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM runs WHERE user_id = $1),
		(SELECT count(*) FROM eval_trials WHERE eval_id = $2 AND run_id IS NOT NULL),
		(SELECT status FROM evals WHERE id = $2)`, s.owner, evalID).Scan(&gotRuns, &gotLinks, &gotStatus); err != nil {
		t.Fatalf("the second connection could not read the eval (it must not block on uncommitted work): %v", err)
	}
	if gotRuns != runs || gotLinks != links || gotStatus != status {
		t.Fatalf("second connection sees runs=%d linked trials=%d status=%q, want %d, %d, %q", gotRuns, gotLinks, gotStatus, runs, links, status)
	}
}

// holdRevisionRow locks revision 1, the one every scenario freezes, FOR UPDATE in a second session and returns
// its release.
func (s *opScenario) holdRevisionRow(t *testing.T) (release func()) {
	t.Helper()
	tx, err := s.env.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), `SELECT 1 FROM model_provider_revisions WHERE provider_id = $1 AND revision = 1 FOR UPDATE`,
		s.def.id); err != nil {
		_ = tx.Rollback(t.Context())
		t.Fatal(err)
	}
	release = func() { _ = tx.Rollback(context.Background()) }
	t.Cleanup(release)
	return release
}

// wantLockTimeout asserts err is the server's lock-timeout error itself, not a typed refusal.
func wantLockTimeout(t *testing.T, err error) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
		t.Fatalf("error = %v, want the lock-timeout PgError 55P03", err)
	}
	for _, typed := range []error{ErrNotFound, ErrCredentialUnavailable, ErrInvalidRequest, ErrAdmissionChanged, ErrCredentialBinding} {
		if errors.Is(err, typed) {
			t.Fatalf("a failed lock wait was reported as the typed refusal %v", typed)
		}
	}
}

func TestEvalOperatorProviderTrialLiveDB(t *testing.T) {
	env := newOpEnv(t)

	t.Run("Codex", func(t *testing.T) {
		testCodexOperatorTrial(t, env)
	})

	t.Run("granted", func(t *testing.T) {
		t.Run("explicit id with a named grant", func(t *testing.T) {
			s := env.newScenario(t, "")
			draft := s.draft(t)
			s.wantFrozenOperator(t, draft.ID, 1)
			for _, c := range draft.AdmissionSummary.Candidates {
				if c.ProviderID == nil || *c.ProviderID != s.def.id || c.ProviderRevision == nil || *c.ProviderRevision != 1 || c.Model != "sonnet" {
					t.Fatalf("draft disclosure = %+v", c)
				}
			}
			view, err := s.confirm(t.Context(), s.svc, draft)
			if err != nil || view.Status != "running" || len(view.Trials) != 2 || view.Trials[0].RunID == nil || view.Trials[1].RunID != nil {
				t.Fatalf("confirm: status=%q trials=%+v err=%v, want running with trial 1 admitted and trial 2 not", view.Status, view.Trials, err)
			}
			s.wantOperatorRun(t, view.Trials[0].ID)
		})
		t.Run("selected source with all-users on", func(t *testing.T) {
			s := env.newScenario(t, "")
			s.def.revoke(s.owner)
			s.def.allowAllUsers()
			s.def.wantGranted(s.owner, true)
			s.selectOperator()
			draft, err := s.create(t.Context(), s.selected("a"), s.selected("b"))
			if err != nil {
				t.Fatalf("create from the selected source: %v", err)
			}
			s.wantFrozenOperator(t, draft.ID, 1)
			view, err := s.confirm(t.Context(), s.svc, draft)
			if err != nil || view.Status != "running" || len(view.Trials) != 2 || view.Trials[0].RunID == nil {
				t.Fatalf("confirm: status=%q trials=%+v err=%v", view.Status, view.Trials, err)
			}
			s.wantOperatorRun(t, view.Trials[0].ID)
		})
		// The per-user-key arm beside it is unchanged: its lock admits the owner's own definition, so the
		// organization-funded arm never runs for it and the candidate freezes user_key with the personal key row.
		t.Run("a personal definition still freezes user_key", func(t *testing.T) {
			s := env.newScenario(t, "")
			provider, key := env.newPersonalProvider(t, s.owner)
			personal := Candidate{Label: "a", Harness: "claude", Model: "sonnet", ProviderID: &provider, Trials: 1}
			draft, err := s.create(t.Context(), personal, s.vendor("b"))
			if err != nil {
				t.Fatal(err)
			}
			a := s.candidates(t, draft.ID)[0]
			if a.ProviderKeyMode.String != "user_key" || uuid.UUID(a.ProviderKeySecretID.Bytes) != key || a.ProviderKeyRev.Int64 != 0 ||
				uuid.UUID(a.ProviderID.Bytes) != provider {
				t.Fatalf("personal candidate froze mode=%q key=%v key_rev=%v provider=%v, want user_key with key row %s at revision 0",
					a.ProviderKeyMode.String, a.ProviderKeySecretID, a.ProviderKeyRev, a.ProviderID, key)
			}
		})
	})

	t.Run("ungranted", func(t *testing.T) {
		states := []struct {
			name  string
			apply func(s *opScenario)
		}{
			{"plain", func(*opScenario) {}},
			{"retired", func(s *opScenario) { s.def.retire() }},
			{"key disabled", func(s *opScenario) { s.def.disableKey() }},
			{"base URL not allowed", func(s *opScenario) { s.resolver.allowed = "" }},
		}
		for _, state := range states {
			for _, source := range []string{"explicit", "selected"} {
				t.Run(state.name+" "+source, func(t *testing.T) {
					s := env.newScenario(t, "")
					s.def.revoke(s.owner)
					s.def.wantGranted(s.owner, false)
					s.def.wantGranted(s.other, true)
					state.apply(s)
					a, b := s.explicit("a"), s.explicit("b")
					if source == "selected" {
						s.selectOperator()
						a, b = s.selected("a"), s.selected("b")
					}
					if _, err := s.create(t.Context(), a, b); !errors.Is(err, ErrNotFound) {
						t.Fatalf("create = %v, want ErrNotFound, as for an unknown id", err)
					}
					if n := s.evalCount(t); n != 0 {
						t.Fatalf("a refused create left %d evals", n)
					}
				})
			}
		}
		t.Run("a Codex candidate with a Claude operator id", func(t *testing.T) {
			s := env.newScenario(t, "")
			id := s.def.id
			codex := Candidate{Label: "a", Harness: "codex", Model: "gpt-6-sol", ProviderID: &id, Trials: 1}
			if _, err := s.create(t.Context(), codex, s.explicit("b")); !errors.Is(err, ErrInvalidRequest) {
				t.Fatalf("create = %v, want a harness mismatch", err)
			}
		})
	})

	// The grant-aware read decides an explicit id before the definition lock, so a caller who is not granted never waits
	// behind an administrator's held definition, while a granted one does.
	t.Run("pre-read never waits", func(t *testing.T) {
		for _, where := range []string{"candidate", "lead reviewer"} {
			t.Run(where, func(t *testing.T) {
				s := env.newScenario(t, "")
				s.def.revoke(s.owner)
				id := s.def.id
				req := s.request(s.explicit("a"), s.vendor("b"))
				if where == "lead reviewer" {
					req = s.request(s.vendor("a"), s.vendor("b"))
					req.LeadReviewer.ProviderID = &id
				}
				release := s.def.holdEdit()
				// The edit is held until after the call returns, so a Create that waited on the definition lock
				// would block to this deadline whatever its length; a generous one only avoids a false red on a
				// slow -race host.
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
				defer cancel()
				start := time.Now()
				if _, err := s.svc.Create(ctx, s.owner, req); !errors.Is(err, ErrNotFound) || ctx.Err() != nil {
					t.Fatalf("ungranted create behind a held edit = %v after %s (deadline hit %t), want ErrNotFound before the deadline", err, time.Since(start), ctx.Err() != nil)
				}
				// Control: once granted, the same request waits for the definition lock the edit holds.
				s.def.grant(s.owner)
				req.IdempotencyKey = uuid.NewString()
				done := make(chan opResult, 1)
				go func() {
					view, err := s.svc.Create(t.Context(), s.owner, req)
					done <- opResult{view, err}
				}()
				env.waitLockWait(t, opDefLockStmt)
				opWantPending(t, done, "while the administrator's edit held the definition")
				release()
				got := opWait(t, done)
				if where == "candidate" && got.err != nil {
					t.Fatalf("granted create after the edit released: %v", got.err)
				}
			})
		}
	})

	t.Run("revision race", func(t *testing.T) {
		s := env.newScenario(t, "")
		edit := s.def.beginEdit()
		done := make(chan opResult, 1)
		go func() {
			view, err := s.create(t.Context(), s.explicit("a"), s.explicit("b"))
			done <- opResult{view, err}
		}()
		env.waitLockWait(t, opDefLockStmt)
		opWantPending(t, done, "while the administrator's edit held the definition")
		if revision := edit.commit(); revision != 2 {
			t.Fatalf("the edit committed revision %d, want 2", revision)
		}
		if n := s.def.prune(); n != 1 {
			t.Fatalf("prune deleted %d revisions, want revision 1 only", n)
		}
		got := opWait(t, done)
		if got.err != nil {
			t.Fatalf("create after the edit: %v", got.err)
		}
		s.wantFrozenOperator(t, got.view.ID, 2)
		if n := s.def.prune(); n != 0 || !s.def.hasRevision(2) {
			t.Fatalf("prune after the freeze deleted %d revisions, revision 2 present %t, want none deleted and revision 2 kept", n, s.def.hasRevision(2))
		}
	})

	t.Run("granted but unusable at create", func(t *testing.T) {
		cases := []struct {
			name     string
			modelMap string
			apply    func(s *opScenario)
			want     error
		}{
			{"retired", "", func(s *opScenario) { s.def.retire() }, ErrCredentialUnavailable},
			{"key missing", "", func(s *opScenario) { s.def.deleteKey() }, ErrCredentialUnavailable},
			{"key disabled", "", func(s *opScenario) { s.def.disableKey() }, ErrCredentialUnavailable},
			{"base URL not allowed", "", func(s *opScenario) { s.resolver.allowed = "" }, ErrCredentialUnavailable},
			{"unmapped model", opHaikuOnlyMap, func(*opScenario) {}, ErrInvalidRequest},
		}
		for _, tc := range cases {
			for _, source := range []string{"explicit", "selected"} {
				t.Run(tc.name+" "+source, func(t *testing.T) {
					s := env.newScenario(t, tc.modelMap)
					tc.apply(s)
					a, b := s.explicit("a"), s.explicit("b")
					if source == "selected" {
						s.selectOperator()
						a, b = s.selected("a"), s.selected("b")
					}
					if _, err := s.create(t.Context(), a, b); !errors.Is(err, tc.want) {
						t.Fatalf("create = %v, want %v", err, tc.want)
					}
					if n := s.evalCount(t); n != 0 {
						t.Fatalf("a refused create left %d evals", n)
					}
				})
			}
		}
	})

	t.Run("changed before confirm", func(t *testing.T) {
		cases := []struct {
			name  string
			apply func(s *opScenario)
			want  error
		}{
			{"revoked", func(s *opScenario) { s.def.revoke(s.owner) }, ErrAdmissionChanged},
			{"key rotated", func(s *opScenario) { s.def.rotateKey() }, ErrAdmissionChanged},
			{"key disabled", func(s *opScenario) { s.def.disableKey() }, ErrAdmissionChanged},
			{"key deleted", func(s *opScenario) { s.def.deleteKey() }, ErrAdmissionChanged},
			{"key deleted and restored under a new id", func(s *opScenario) { s.def.deleteKey(); s.def.restoreKey() }, ErrAdmissionChanged},
			{"retired", func(s *opScenario) { s.def.retire() }, ErrAdmissionChanged},
			{"destination removed", func(s *opScenario) { s.resolver.allowed = "" }, ErrCredentialUnavailable},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				s := env.newScenario(t, "")
				draft := s.draft(t)
				tc.apply(s)
				if _, err := s.confirm(t.Context(), s.svc, draft); !errors.Is(err, tc.want) {
					t.Fatalf("confirm = %v, want %v", err, tc.want)
				}
				s.wantDraftUntouched(t, draft)
				if tc.name == "revoked" {
					s.def.wantGranted(s.other, true)
				}
				if tc.name == "destination removed" {
					s.resolver.allowed = opBase
					view, err := s.confirm(t.Context(), s.svc, draft)
					if err != nil || view.Status != "running" {
						t.Fatalf("confirm after the destination returned: status=%q err=%v", view.Status, err)
					}
				}
			})
		}
		t.Run("an admin edit admits on the frozen revision", func(t *testing.T) {
			s := env.newScenario(t, "")
			draft := s.draft(t)
			if revision := s.def.edit(); revision != 2 {
				t.Fatalf("the edit committed revision %d, want 2", revision)
			}
			if n := s.def.prune(); n != 0 || !s.def.hasRevision(1) {
				t.Fatalf("prune deleted %d revisions, revision 1 present %t, want the frozen revision kept", n, s.def.hasRevision(1))
			}
			view, err := s.confirm(t.Context(), s.svc, draft)
			if err != nil || view.Status != "running" || view.Trials[0].RunID == nil {
				t.Fatalf("confirm after the edit: status=%q err=%v", view.Status, err)
			}
			s.wantOperatorRun(t, view.Trials[0].ID)
		})
	})

	t.Run("progression", func(t *testing.T) {
		t.Run("advance admits the next trial while granted", func(t *testing.T) {
			s := env.newScenario(t, "")
			view := s.running(t)
			s.completeTrial(t, view.Trials[0].ID)
			if err := s.svc.Advance(t.Context(), s.owner, view.ID); err != nil {
				t.Fatal(err)
			}
			if s.runCount(t) != 2 || s.trialLinks(t, view.ID) != 2 {
				t.Fatalf("runs=%d linked trials=%d, want both trials admitted", s.runCount(t), s.trialLinks(t, view.ID))
			}
			s.wantOperatorRun(t, view.Trials[1].ID)
		})
		t.Run("a revoke stops admission", func(t *testing.T) {
			s := env.newScenario(t, "")
			tr := &opTracer{}
			svc := s.serviceOn(env.newPool(t, store.WithQueryTracer(tr)))
			view := s.running(t)
			s.completeTrial(t, view.Trials[0].ID)
			s.def.revoke(s.owner)
			if err := svc.Advance(t.Context(), s.owner, view.ID); err != nil {
				t.Fatalf("advance after the revoke: %v, want the admission stopped without an error", err)
			}
			status, reason := s.evalState(t, view.ID)
			trialStatus, trialReason := s.trialState(t, view.Trials[1].ID)
			if status != "failed" || reason != workersvc.EvalConfigurationInvalidated ||
				trialStatus != "not_started" || trialReason == nil || *trialReason != workersvc.EvalConfigurationInvalidated {
				t.Fatalf("eval %q/%q, trial 2 %q/%v, want failed/%s and a not_started trial carrying %s",
					status, reason, trialStatus, trialReason, workersvc.EvalConfigurationInvalidated, workersvc.EvalConfigurationInvalidated)
			}
			if s.runCount(t) != 1 {
				t.Fatalf("runs = %d, want only trial 1's", s.runCount(t))
			}
			if n := len(tr.named(opStopStmt)); n != 1 {
				t.Fatalf("StopEvalAdmission ran %d times, want once", n)
			}
		})
	})

	t.Run("two-session revoke", func(t *testing.T) {
		// Each draft below has exactly ONE organization-funded candidate. With two on the same definition the second
		// candidate's checks would run after the revoke committed and refuse it whatever the first one read.
		t.Run("confirm", func(t *testing.T) {
			s := env.newScenario(t, "")
			draft, err := s.create(t.Context(), s.explicit("a"), s.vendor("b"))
			if err != nil {
				t.Fatal(err)
			}
			finish := s.def.beginRevoke(s.owner)
			done := s.confirmAsync(t.Context(), s.svc, draft)
			env.waitLockWait(t, opDefLockStmt)
			opWantPending(t, done, "while the revoke held the definition")
			finish()
			if got := opWait(t, done); !errors.Is(got.err, ErrAdmissionChanged) {
				t.Fatalf("confirm after the revoke committed = %v, want ErrAdmissionChanged", got.err)
			}
			s.wantDraftUntouched(t, draft)
			s.def.wantGranted(s.other, true)
			s.def.wantGranted(s.owner, false)
		})
		// Confirm validates a candidate twice (before the confirmation and again when it admits the first trial),
		// and the second look runs after the revoke committed. Advance validates the next trial's candidate once,
		// so it alone shows that the grant is read after the wait and not before it.
		t.Run("advance", func(t *testing.T) {
			s := env.newScenario(t, "")
			view := s.running(t)
			s.completeTrial(t, view.Trials[0].ID)
			finish := s.def.beginRevoke(s.owner)
			done := s.advanceAsync(t.Context(), s.svc, view.ID)
			env.waitLockWait(t, opDefLockStmt)
			opWantPending(t, done, "while the revoke held the definition")
			finish()
			if err := opWait(t, done); err != nil {
				t.Fatalf("advance after the revoke committed: %v, want the admission stopped without an error", err)
			}
			status, reason := s.evalState(t, view.ID)
			if status != "failed" || reason != workersvc.EvalConfigurationInvalidated || s.runCount(t) != 1 {
				t.Fatalf("eval %q/%q with %d runs after the revoke, want failed/%s with only trial 1's run",
					status, reason, s.runCount(t), workersvc.EvalConfigurationInvalidated)
			}
		})
		// The grant the freeze read before it waited is stale once the revoke commits: the facts it keeps are
		// the ones read after the lock.
		for _, source := range []string{"explicit", "selected"} {
			t.Run("create "+source, func(t *testing.T) {
				s := env.newScenario(t, "")
				a, b, stmt := s.explicit("a"), s.vendor("b"), opDefLockStmt
				if source == "selected" {
					// Every candidate without a provider takes the selected source, so the other one names a
					// personal definition.
					s.selectOperator()
					personal, _ := env.newPersonalProvider(t, s.owner)
					a, b, stmt = s.selected("a"), Candidate{Label: "b", Harness: "claude", Model: "sonnet", ProviderID: &personal, Trials: 1}, opSelectedLockStmt
				}
				finish := s.def.beginRevoke(s.owner)
				done := make(chan opResult, 1)
				go func() {
					view, err := s.create(t.Context(), a, b)
					done <- opResult{view, err}
				}()
				env.waitLockWait(t, stmt)
				opWantPending(t, done, "while the revoke held the definition")
				finish()
				if got := opWait(t, done); !errors.Is(got.err, ErrNotFound) {
					t.Fatalf("create after the revoke committed = %v, want ErrNotFound", got.err)
				}
				if n := s.evalCount(t); n != 0 {
					t.Fatalf("a refused create left %d evals", n)
				}
				s.def.wantGranted(s.other, true)
			})
		}
	})

	t.Run("visibility", func(t *testing.T) {
		t.Run("confirm pauses after admission", func(t *testing.T) {
			s := env.newScenario(t, "")
			draft := s.draft(t)
			tr := &opTracer{}
			svc := s.serviceOn(env.newPool(t, store.WithQueryTracer(tr)))
			pause := tr.pauseAfter(t, "", opAdmitStmt)
			done := s.confirmAsync(t.Context(), svc, draft)
			pause.waitReached(t)
			if stmts := tr.named(opAdmitStmt); len(stmts) != 1 || stmts[0].err != nil {
				t.Fatalf("admission statements = %+v, want one that succeeded", stmts)
			}
			s.wantSeen(t, draft.ID, 0, 0, "draft")
			pause.resume()
			if got := opWait(t, done); got.err != nil || got.view.Status != "running" {
				t.Fatalf("confirm = status %q err %v", got.view.Status, got.err)
			}
			s.wantSeen(t, draft.ID, 1, 1, "running")
		})
		t.Run("advance pauses after the savepoint release", func(t *testing.T) {
			s := env.newScenario(t, "")
			view := s.running(t)
			s.completeTrial(t, view.Trials[0].ID)
			tr := &opTracer{}
			svc := s.serviceOn(env.newPool(t, store.WithQueryTracer(tr)))
			pause := tr.pauseAfter(t, opAdmitStmt, "release savepoint")
			done := s.advanceAsync(t.Context(), svc, view.ID)
			pause.waitReached(t)
			s.wantSeen(t, view.ID, 1, 1, "running")
			pause.resume()
			if err := opWait(t, done); err != nil {
				t.Fatal(err)
			}
			s.wantSeen(t, view.ID, 2, 2, "running")
		})
		// A single Advance or Confirm admits at most one trial (advanceLocked takes the next pending one), so
		// there is no earlier trial of the same call to find after the cancel.
		t.Run("a cancel after admission leaves nothing visible", func(t *testing.T) {
			t.Run("confirm", func(t *testing.T) {
				s := env.newScenario(t, "")
				draft := s.draft(t)
				tr := &opTracer{}
				svc := s.serviceOn(env.newPool(t, store.WithQueryTracer(tr)))
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				tr.cancelAfterAdmission(cancel)
				if _, err := s.confirm(ctx, svc, draft); err == nil {
					t.Fatal("confirm succeeded after its context was cancelled")
				}
				if len(tr.named(opAdmitStmt)) != 1 {
					t.Fatal("the admission statement never ran, so the cancel proved nothing")
				}
				s.wantSeen(t, draft.ID, 0, 0, "draft")
			})
			t.Run("advance", func(t *testing.T) {
				s := env.newScenario(t, "")
				view := s.running(t)
				s.completeTrial(t, view.Trials[0].ID)
				tr := &opTracer{}
				svc := s.serviceOn(env.newPool(t, store.WithQueryTracer(tr)))
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				tr.cancelAfterAdmission(cancel)
				if err := svc.Advance(ctx, s.owner, view.ID); err == nil {
					t.Fatal("advance succeeded after its context was cancelled")
				}
				if len(tr.named(opAdmitStmt)) != 1 {
					t.Fatal("the admission statement never ran, so the cancel proved nothing")
				}
				s.wantSeen(t, view.ID, 1, 1, "running")
				if status, reason := s.trialState(t, view.Trials[1].ID); status != "not_started" || reason != nil {
					t.Fatalf("trial 2 = %q/%v after the cancelled advance, want not_started with no reason", status, reason)
				}
			})
		})
	})

	t.Run("replay", func(t *testing.T) {
		t.Run("a committed admission is not repeated", func(t *testing.T) {
			s := env.newScenario(t, "")
			draft := s.draft(t)
			first, err := s.confirm(t.Context(), s.svc, draft)
			if err != nil {
				t.Fatal(err)
			}
			second, err := s.confirm(t.Context(), s.svc, draft)
			if err != nil || !reflect.DeepEqual(first, second) {
				t.Fatalf("replayed confirm: err=%v, same view %t (status %q then %q, %d then %d trials)",
					err, reflect.DeepEqual(first, second), first.Status, second.Status, len(first.Trials), len(second.Trials))
			}
			if err := s.svc.Advance(t.Context(), s.owner, draft.ID); err != nil {
				t.Fatal(err)
			}
			if s.runCount(t) != 1 || s.trialLinks(t, draft.ID) != 1 {
				t.Fatalf("runs=%d linked trials=%d after the replays, want the one admitted trial", s.runCount(t), s.trialLinks(t, draft.ID))
			}
		})
		t.Run("a rolled-back admission is admitted once by the next confirm", func(t *testing.T) {
			s := env.newScenario(t, "")
			draft := s.draft(t)
			tr := &opTracer{}
			svc := s.serviceOn(env.newPool(t, store.WithQueryTracer(tr)))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			tr.cancelAfterAdmission(cancel)
			if _, err := s.confirm(ctx, svc, draft); err == nil {
				t.Fatal("confirm succeeded after its context was cancelled")
			}
			s.wantDraftUntouched(t, draft)
			view, err := s.confirm(t.Context(), s.svc, draft)
			if err != nil || view.Status != "running" {
				t.Fatalf("confirm after the rollback: status=%q err=%v", view.Status, err)
			}
			if s.runCount(t) != 1 || s.trialLinks(t, draft.ID) != 1 {
				t.Fatalf("runs=%d linked trials=%d, want exactly one admission", s.runCount(t), s.trialLinks(t, draft.ID))
			}
		})
	})

	// An operational error is returned as it is: no typed refusal, no stopped eval, nothing committed, and the
	// call may be repeated once the cause is gone.
	t.Run("operational errors", func(t *testing.T) {
		// A lock wait that times out inside the freeze is neither an unknown definition nor a refusal: only no
		// row, or a fact that no longer matches, is typed. The freeze is repeatable once the cause is gone.
		for _, source := range []string{"explicit", "selected", "personal"} {
			t.Run("create "+source, func(t *testing.T) {
				s := env.newScenario(t, "")
				a, b := s.explicit("a"), s.explicit("b")
				var release func()
				switch source {
				case "selected":
					s.selectOperator()
					a, b = s.selected("a"), s.selected("b")
					release = s.def.holdEdit()
				case "personal":
					provider, _ := env.newPersonalProvider(t, s.owner)
					a = Candidate{Label: "a", Harness: "claude", Model: "sonnet", ProviderID: &provider, Trials: 1}
					tx, err := env.pool.Begin(t.Context())
					if err != nil {
						t.Fatal(err)
					}
					if _, err := tx.Exec(t.Context(), `SELECT 1 FROM model_providers WHERE id = $1 FOR NO KEY UPDATE`, provider); err != nil {
						_ = tx.Rollback(t.Context())
						t.Fatal(err)
					}
					release = func() { _ = tx.Rollback(context.Background()) }
					t.Cleanup(release)
				default:
					release = s.def.holdEdit()
				}
				svc := s.serviceOn(env.newPool(t, opLockTimeout("200ms")))
				_, err := svc.Create(t.Context(), s.owner, s.request(a, b))
				wantLockTimeout(t, err)
				if n := s.evalCount(t); n != 0 {
					t.Fatalf("a failed create left %d evals", n)
				}
				release()
				if _, err := svc.Create(t.Context(), s.owner, s.request(a, b)); err != nil {
					t.Fatalf("create once the lock was released: %v", err)
				}
			})
		}
		t.Run("confirm", func(t *testing.T) {
			s := env.newScenario(t, "")
			draft := s.draft(t)
			tr := &opTracer{}
			svc := s.serviceOn(env.newPool(t, store.WithQueryTracer(tr), opLockTimeout("200ms")))
			release := s.holdRevisionRow(t)
			_, err := s.confirm(t.Context(), svc, draft)
			wantLockTimeout(t, err)
			s.wantDraftUntouched(t, draft)
			if n := len(tr.named(opStopStmt)); n != 0 {
				t.Fatalf("StopEvalAdmission ran %d times for an operational error", n)
			}
			release()
			if view, err := s.confirm(t.Context(), svc, draft); err != nil || view.Status != "running" {
				t.Fatalf("confirm once the row was released: status=%q err=%v", view.Status, err)
			}
		})
		t.Run("advance", func(t *testing.T) {
			s := env.newScenario(t, "")
			view := s.running(t)
			s.completeTrial(t, view.Trials[0].ID)
			tr := &opTracer{}
			svc := s.serviceOn(env.newPool(t, store.WithQueryTracer(tr), opLockTimeout("200ms")))
			release := s.holdRevisionRow(t)
			wantLockTimeout(t, svc.Advance(t.Context(), s.owner, view.ID))
			status, reason := s.evalState(t, view.ID)
			trialStatus, trialReason := s.trialState(t, view.Trials[1].ID)
			if status != "running" || reason != "" || trialStatus != "not_started" || trialReason != nil || s.runCount(t) != 1 {
				t.Fatalf("after the failed advance: eval %q/%q, trial 2 %q/%v, runs %d, want a running eval, an untouched trial 2 and one run",
					status, reason, trialStatus, trialReason, s.runCount(t))
			}
			if n := len(tr.named(opStopStmt)); n != 0 {
				t.Fatalf("StopEvalAdmission ran %d times for an operational error", n)
			}
			release()
			if err := svc.Advance(t.Context(), s.owner, view.ID); err != nil || s.runCount(t) != 2 {
				t.Fatalf("advance once the row was released: err=%v runs=%d, want trial 2 admitted", err, s.runCount(t))
			}
		})
	})

	t.Run("revision retention", func(t *testing.T) {
		s := env.newScenario(t, "")
		draft := s.draft(t)
		s.def.edit()
		if n := s.def.prune(); n != 0 || !s.def.hasRevision(1) {
			t.Fatalf("after the freeze: prune deleted %d, revision 1 present %t, want the frozen revision kept", n, s.def.hasRevision(1))
		}
		view, err := s.confirm(t.Context(), s.svc, draft)
		if err != nil || view.Status != "running" {
			t.Fatalf("confirm: status=%q err=%v", view.Status, err)
		}
		s.def.edit()
		// Revision 2 is now neither current nor referenced, so the prune is live; revision 1 is referenced by the
		// candidates and the admitted run.
		if n := s.def.prune(); n != 1 || s.def.hasRevision(2) || !s.def.hasRevision(1) || !s.def.hasRevision(3) {
			t.Fatalf("after the admission: prune deleted %d, revisions 1/2/3 present %t/%t/%t, want only revision 2 deleted",
				n, s.def.hasRevision(1), s.def.hasRevision(2), s.def.hasRevision(3))
		}
		s.wantOperatorRun(t, view.Trials[0].ID)
	})

	t.Run("no fallback to a personal key", func(t *testing.T) {
		s := env.newScenario(t, "")
		s.def.plantDecoy(s.owner)
		tr := &opTracer{}
		svc := s.serviceOn(env.newPool(t, store.WithQueryTracer(tr)))
		draft, err := svc.Create(t.Context(), s.owner, s.request(s.explicit("a"), s.explicit("b")))
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		s.wantFrozenOperator(t, draft.ID, 1)
		view, err := s.confirm(t.Context(), svc, draft)
		if err != nil || view.Status != "running" {
			t.Fatalf("confirm: status=%q err=%v", view.Status, err)
		}
		s.wantOperatorRun(t, view.Trials[0].ID)
		// Positive control: the argument trace does see the custody id where it is a bound argument.
		if !tr.argsMention("-- name: CreateEvalCandidate", s.def.custody) {
			t.Fatal("the argument trace did not see the custody id reach the candidate insert")
		}
		if tr.argsMention("user_secrets", s.def.custody) {
			t.Fatal("a statement over the personal secrets received the custody id as an argument")
		}
		for _, name := range []string{"GetModelProviderRevisionForOwner", "GetProviderBindingKeyByID", "LockProviderBindingKeyForShareNowait"} {
			if n := len(tr.named("-- name: " + name + " ")); n != 0 {
				t.Fatalf("an organization-funded eval ran the per-user-key statement %s %d times", name, n)
			}
		}
	})
}

func testCodexOperatorTrial(t *testing.T, env *opEnv) {
	for _, source := range []string{"explicit", "selected"} {
		t.Run(source, func(t *testing.T) {
			t.Run("granted", func(t *testing.T) {
				s := env.newScenarioFor(t, "codex", "")
				candidate := s.explicit
				if source == "selected" {
					s.def.revoke(s.owner)
					s.def.allowAllUsers()
					s.selectOperator()
					candidate = s.selected
				}
				draft, err := s.create(t.Context(), candidate("a"), candidate("b"))
				if err != nil {
					t.Fatalf("create a granted Codex draft: %v", err)
				}
				s.wantFrozenOperator(t, draft.ID, 1)
				disclosed := draft.AdmissionSummary.Candidates
				if len(disclosed) != 2 {
					t.Fatalf("draft disclosed %d candidates, want two", len(disclosed))
				}
				for _, c := range disclosed {
					if c.Harness != "codex" || c.Model != opCodexModel || c.ProviderID == nil || *c.ProviderID != s.def.id ||
						c.ProviderRevision == nil || *c.ProviderRevision != 1 {
						t.Fatalf("draft candidate disclosure = %+v, want the frozen Codex provider, revision and model", c)
					}
				}
				view, err := s.confirm(t.Context(), s.svc, draft)
				if err != nil || view.Status != "running" || len(view.Trials) != 2 || view.Trials[0].RunID == nil || view.Trials[1].RunID != nil {
					t.Fatalf("confirm: status=%q trials=%+v err=%v, want only the first trial admitted", view.Status, view.Trials, err)
				}
				s.wantOperatorRun(t, view.Trials[0].ID)
				s.completeTrial(t, view.Trials[0].ID)
				if err := s.svc.Advance(t.Context(), s.owner, view.ID); err != nil {
					t.Fatalf("advance with the grant intact: %v", err)
				}
				s.wantOperatorRun(t, view.Trials[1].ID)
			})
			t.Run("ungranted", func(t *testing.T) {
				s := env.newScenarioFor(t, "codex", "")
				candidate := s.explicit
				if source == "selected" {
					s.selectOperator()
					candidate = s.selected
				}
				s.def.revoke(s.owner)
				s.def.wantGranted(s.other, true)
				if _, err := s.create(t.Context(), candidate("a"), candidate("b")); !errors.Is(err, ErrNotFound) {
					t.Fatalf("create after revocation = %v, want ErrNotFound", err)
				}
				if got := s.evalCount(t); got != 0 {
					t.Fatalf("ungranted create left %d evals, want zero", got)
				}
			})
		})
	}

	cases := []struct {
		name        string
		apply       func(*opScenario)
		wantConfirm error
	}{
		{"revoked", func(s *opScenario) { s.def.revoke(s.owner) }, ErrAdmissionChanged},
		{"key_rotated", func(s *opScenario) { s.def.rotateKey() }, ErrAdmissionChanged},
		{"destination_removed", func(s *opScenario) { s.resolver.allowed = "" }, ErrCredentialUnavailable},
		{"retired", func(s *opScenario) { s.def.retire() }, ErrAdmissionChanged},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("before_confirm", func(t *testing.T) {
				s := env.newScenarioFor(t, "codex", "")
				draft := s.draft(t)
				tc.apply(s)
				if _, err := s.confirm(t.Context(), s.svc, draft); !errors.Is(err, tc.wantConfirm) {
					t.Fatalf("confirm = %v, want %v", err, tc.wantConfirm)
				}
				s.wantDraftUntouched(t, draft)
			})
			t.Run("during_progression", func(t *testing.T) {
				s := env.newScenarioFor(t, "codex", "")
				view := s.running(t)
				s.completeTrial(t, view.Trials[0].ID)
				tc.apply(s)
				if err := s.svc.Advance(t.Context(), s.owner, view.ID); err != nil {
					t.Fatalf("advance after %s: %v", tc.name, err)
				}
				got, err := s.svc.Get(t.Context(), s.owner, view.ID)
				const invalidated = workersvc.EvalConfigurationInvalidated
				if err != nil || got.Status != "failed" || got.FailureReason != invalidated || len(got.Trials) != 2 {
					t.Fatalf("eval = %q/%q with %d trials, err=%v, want failed/%s with two trials",
						got.Status, got.FailureReason, len(got.Trials), err, invalidated)
				}
				first, second := got.Trials[0], got.Trials[1]
				if first.Status != "completed" || first.RunID == nil || *first.RunID != *view.Trials[0].RunID || first.FailureReason != nil {
					t.Fatalf("the settled first trial changed: %+v", first)
				}
				if second.Status != "not_started" || second.RunID != nil || second.FailureReason == nil || *second.FailureReason != invalidated {
					t.Fatalf("second trial = %+v, want not_started/%s without a run", second, invalidated)
				}
				if n := s.runCount(t); n != 1 {
					t.Fatalf("runs = %d, want only the original trial run", n)
				}
			})
		})
	}
}
