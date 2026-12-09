package schedsvc

import (
	"bytes"
	"context"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

const scheduleProviderBase = "https://gateway.example/v1"

func (fx *onceRetryFx) provider(t *testing.T, name string) (uuid.UUID, uuid.UUID) {
	t.Helper()
	p, err := fx.q.InsertModelProvider(fx.ctx, store.InsertModelProviderParams{OwnerUserID: fx.user, Name: name, Engine: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	err = fx.q.InsertModelProviderRevision(fx.ctx, store.InsertModelProviderRevisionParams{
		ProviderID: p.ID, Revision: 1, Protocol: "anthropic_messages", AuthStyle: "bearer", BaseUrl: scheduleProviderBase,
		ModelMap: []byte(`{"sonnet":{"model":"gw-sonnet"},"opus":{"model":"gw-opus"},"haiku":{"model":"gw-haiku"}}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := fx.box.Seal([]byte("schedule-gateway-material-" + name))
	if err != nil {
		t.Fatal(err)
	}
	key, err := fx.q.InsertProviderKeySecret(fx.ctx, store.InsertProviderKeySecretParams{UserID: fx.user, Label: name, Ciphertext: sealed, SealedWith: "master", ProviderID: pgtype.UUID{Bytes: p.ID, Valid: true}})
	if err != nil {
		t.Fatal(err)
	}
	return p.ID, key.ID
}

func (fx *onceRetryFx) providerScheduler(hook func(context.Context)) {
	fx.t.Helper()
	p := workersvc.Params{ProviderAllowedBaseURLs: []string{scheduleProviderBase}, BeforeNamedProviderLock: hook}
	svc := workersvc.New(fx.q, fx.box, p)
	svc.SetTxBeginner(fx.pool)
	fx.svc = svc
	fx.runs.Service = svc
}

func (fx *onceRetryFx) providerChoice(t *testing.T, mode string, id uuid.UUID) store.RunSchedule {
	t.Helper()
	s, err := fx.q.UpdateScheduleProviderChoice(fx.ctx, store.UpdateScheduleProviderChoiceParams{ID: fx.id, UserID: fx.user,
		ProviderChoiceMode: pgtype.Text{String: mode, Valid: mode != ""}, ProviderChoiceID: pgtype.UUID{Bytes: id, Valid: id != uuid.Nil}})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (fx *onceRetryFx) configureProviderSchedule(t *testing.T, target string, recurring, auto bool) {
	t.Helper()
	_, err := fx.pool.Exec(fx.ctx, `UPDATE run_schedules SET target=$2, auto_approve=$4,
		harness='claude',
		issue_iid=CASE WHEN $2='issue' THEN 96 END,
		labels=CASE WHEN $2='sweep' THEN '["uzi"]'::jsonb END,
		timing=CASE WHEN $3 THEN 'recurring' ELSE 'once' END,
		cron_expr=CASE WHEN $3 THEN '0 2 * * *' END,
		run_at=CASE WHEN $3 THEN NULL ELSE run_at END,
		max_issues=CASE WHEN $2='sweep' THEN max_issues END
		WHERE id=$1`, fx.id, target, recurring, auto)
	if err != nil {
		t.Fatal(err)
	}
}

func (fx *onceRetryFx) assertProviderRun(t *testing.T, iid int64, named uuid.UUID, auto bool) {
	t.Helper()
	rows := fx.runsFor(iid)
	if len(rows) != 1 {
		t.Fatalf("issue %d produced %d runs", iid, len(rows))
	}
	r, err := fx.q.GetRunByID(fx.ctx, rows[0].ID)
	wantMode := "named"
	if named == uuid.Nil {
		wantMode = "none"
	}
	wantTrigger := "schedule"
	if auto {
		wantTrigger = "autopilot"
	}
	if err != nil || r.TriggerSource != wantTrigger || (!auto && r.AutoApprove) || r.ProviderChoice.String != wantMode ||
		r.ModelProviderID.Valid != (named != uuid.Nil) || uuid.UUID(r.ModelProviderID.Bytes) != named {
		t.Fatalf("issue %d: provider=%v, mode=%v, auto=%v, err=%v", iid, r.ModelProviderID, r.ProviderChoice, r.AutoApprove, err)
	}
}

func TestNamedScheduleIssueAndSweepDispatchLiveDB(t *testing.T) {
	for _, target := range []string{"issue", "sweep"} {
		for _, recurring := range []bool{false, true} {
			for _, tick := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s_recurring_%t_tick_%t", target, recurring, tick), func(t *testing.T) {
					fx := newOnceRetryFx(t, 1)
					fx.issues(96)
					// The named choice must win even when account Claude is disabled.
					fx.setPin(false)
					fx.configureProviderSchedule(t, target, recurring, tick)
					provider, _ := fx.provider(t, "selected")
					fx.providerScheduler(nil)
					sc := fx.providerChoice(t, "named", provider)
					if tick {
						fx.fire(sc)
						now := fx.row()
						if now.LastFiredAt.Valid == false || (recurring && (!now.NextFireAt.Valid || !now.NextFireAt.Time.After(sc.NextFireAt.Time))) ||
							(!recurring && (now.Status != "fired" || now.NextFireAt.Valid)) {
							t.Fatalf("tick did not settle: status %s due %v", now.Status, now.NextFireAt)
						}
					} else {
						out, err := fx.sched.RunNow(fx.ctx, sc)
						if err != nil || len(out.Started) != 1 {
							t.Fatalf("Run Now = %+v, %v", out, err)
						}
						assertRunNowScheduleUnchanged(t, sc, fx.row())
					}
					fx.assertProviderRun(t, 96, provider, tick)
				})
			}
		}
	}
}

func assertRunNowScheduleUnchanged(t *testing.T, before, after store.RunSchedule) {
	t.Helper()
	if before.Status != after.Status || before.NextFireAt != after.NextFireAt || before.LastFiredAt != after.LastFiredAt ||
		!bytes.Equal(before.LastFire, after.LastFire) || !bytes.Equal(before.RecentFires, after.RecentFires) {
		t.Fatal("Run Now changed the saved schedule's timing or fire history")
	}
}

func TestNamedScheduleUnavailableBeforeCandidatesLiveDB(t *testing.T) {
	for _, tc := range []struct {
		name, sql, detail string
		recurring         bool
	}{
		{name: "retired", sql: `UPDATE model_providers SET retired_at=now() WHERE id=$1 AND $2::uuid IS NOT NULL`, detail: "retired"},
		{name: "disabled", sql: `UPDATE user_secrets SET disabled_at=now() WHERE id=$2 AND provider_id=$1`, detail: "key_disabled", recurring: true},
		{name: "deleted", sql: `DELETE FROM model_providers WHERE id=$1 AND $2::uuid IS NOT NULL`, detail: "provider_missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newOnceRetryFx(t, 2) // No candidate issues: the missing provider must still be reported.
			fx.configureProviderSchedule(t, "sweep", tc.recurring, true)
			id, key := fx.provider(t, "unavailable")
			fx.providerScheduler(nil)
			sc := fx.providerChoice(t, "named", id)
			if tc.name == "deleted" {
				if _, err := fx.pool.Exec(fx.ctx, `DELETE FROM user_secrets WHERE id=$1`, key); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := fx.pool.Exec(fx.ctx, tc.sql, id, key); err != nil {
				t.Fatal(err)
			}
			out, err := fx.sched.RunNow(fx.ctx, sc)
			if err != nil || len(out.Started) != 0 || len(out.Skips) != 1 || out.Skips[0].Reason != SkipProviderSourceUnusable || out.Skips[0].Detail != tc.detail {
				t.Fatalf("Run Now = %+v, %v", out, err)
			}
			assertRunNowScheduleUnchanged(t, sc, fx.row())
			fx.fire(sc)
			next := fx.row()
			skip := fx.lastFire(next).Skips
			if len(skip) != 1 || skip[0].Reason != string(SkipProviderSourceUnusable) || skip[0].Detail != tc.detail ||
				(next.NextFireAt.Time.After(sc.NextFireAt.Time) != tc.recurring) || next.LastFiredAt.Valid != tc.recurring || fx.totalRuns() != 0 {
				t.Fatalf("tick skip=%+v due=%v fired=%v", skip, next.NextFireAt, next.LastFiredAt)
			}
			if !next.ProviderChoiceID.Valid || uuid.UUID(next.ProviderChoiceID.Bytes) != id {
				t.Fatal("unavailable UUID disappeared from the saved schedule")
			}
		})
	}
}

func TestNamedOnceSweepHoldsAfterPartialThenCompletesLiveDB(t *testing.T) {
	fx := newOnceRetryFx(t, 3)
	fx.issues(96, 97, 98)
	id, key := fx.provider(t, "rotation")
	added := 0
	var mutationErr error
	fx.providerScheduler(func(ctx context.Context) {
		added++
		if added == 2 {
			_, mutationErr = fx.pool.Exec(ctx, `UPDATE user_secrets SET disabled_at=now(),enablement_rev=enablement_rev+1 WHERE id=$1`, key)
		}
	})
	sc := fx.providerChoice(t, "named", id)
	fx.fire(sc)
	if mutationErr != nil {
		t.Fatal(mutationErr)
	}
	held := fx.row()
	fx.wantPending(held)
	rec := fx.lastFire(held)
	fx.wantStarted(rec, 96)
	if len(rec.Skips) != 1 || rec.Skips[0].Reason != string(SkipProviderSourceUnusable) || rec.Skips[0].Detail != "key_disabled" || len(fx.ledger(sc.FireEpoch)) != 1 {
		t.Fatalf("partial hold = %+v", rec)
	}
	fx.setRunStatus(96, "completed")
	// The second attempt starts with prior progress and still sees a disabled key.
	fx.fire(held)
	fx.wantPending(fx.row())
	fx.wantStarted(fx.lastFire(fx.row()), 96)
	if _, err := fx.pool.Exec(fx.ctx, `UPDATE user_secrets SET disabled_at=NULL,enablement_rev=enablement_rev+1 WHERE id=$1`, key); err != nil {
		t.Fatal(err)
	}
	fx.providerScheduler(nil)
	fx.fire(fx.row())
	done := fx.row()
	fx.wantStarted(fx.lastFire(done), 96, 97, 98)
	if done.Status != "fired" || done.NextFireAt.Valid || fx.totalRuns() != 3 || len(fx.ledger(sc.FireEpoch)) != 3 {
		t.Fatalf("repair did not finish the same fire: status %q ledger %d runs %d", done.Status, len(fx.ledger(sc.FireEpoch)), fx.totalRuns())
	}
}

func TestVendorSchedulePinDoesNotInheritProviderLiveDB(t *testing.T) {
	for _, tick := range []bool{false, true} {
		t.Run(fmt.Sprintf("tick_%t", tick), func(t *testing.T) {
			fx := newOnceRetryFx(t, 1)
			fx.issues(96)
			id, _ := fx.provider(t, "account-source")
			fx.providerScheduler(nil)
			if _, err := fx.pool.Exec(fx.ctx, `UPDATE users SET claude_provider_id=$2,claude_provider_scope_id=id WHERE id=$1`, fx.user, id); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_, _ = fx.pool.Exec(context.Background(), `UPDATE users SET claude_provider_id=NULL,claude_provider_scope_id=NULL WHERE id=$1`, fx.user)
			})
			fx.pinCredential()
			sc := fx.providerChoice(t, "vendor_only", uuid.Nil)
			if tick {
				fx.fire(sc)
			} else {
				out, err := fx.sched.RunNow(fx.ctx, sc)
				if err != nil || len(out.Started) != 1 {
					t.Fatalf("vendor-only Run Now = %+v, %v", out, err)
				}
				assertRunNowScheduleUnchanged(t, sc, fx.row())
			}
			fx.assertProviderRun(t, 96, uuid.Nil, true)
			rows := fx.runsFor(96)
			run, err := fx.q.GetRunByID(fx.ctx, rows[0].ID)
			if err != nil || run.Harness != "claude" || !run.CredentialOverrideSecretID.Valid || uuid.UUID(run.CredentialOverrideSecretID.Bytes) != fx.token {
				t.Fatalf("vendor-only pin was dropped: %v, %v", run.CredentialOverrideSecretID, err)
			}
		})
	}
}

func TestNamedScheduleLabelConflictLiveDB(t *testing.T) {
	fx := newOnceRetryFx(t, 1)
	fx.issues(96)
	id, _ := fx.provider(t, "claude-gateway")
	fx.providerScheduler(nil)
	fx.sched.forge = &fakeBuilder{f: &fakeForge{issue: forge.Issue{Title: "conflicting label", Labels: []string{"uzi", "harness::codex"}}}}
	sc := fx.providerChoice(t, "named", id)
	out, err := fx.sched.RunNow(fx.ctx, sc)
	if err != nil || len(out.Skips) != 1 || out.Skips[0].Reason != SkipHarnessLabelConflict || len(out.Started) != 0 || fx.totalRuns() != 0 {
		t.Fatalf("named provider and label conflict yielded %+v, %v", out, err)
	}
}

func TestNamedScheduleRunNowRetainsStartsOnLateRefusalLiveDB(t *testing.T) {
	fx := newOnceRetryFx(t, 2)
	fx.issues(96, 97)
	id, key := fx.provider(t, "run-now-gateway")
	admissions := 0
	var mutationErr error
	fx.providerScheduler(func(ctx context.Context) {
		admissions++
		if admissions == 2 {
			_, mutationErr = fx.pool.Exec(ctx, `UPDATE user_secrets SET disabled_at=now(),enablement_rev=enablement_rev+1 WHERE id=$1`, key)
		}
	})
	sc := fx.providerChoice(t, "named", id)
	out, err := fx.sched.RunNow(fx.ctx, sc)
	if mutationErr != nil {
		t.Fatal(mutationErr)
	}
	if err != nil || len(out.Started) != 1 || len(out.Skips) != 1 || out.Skips[0].Reason != SkipProviderSourceUnusable ||
		out.Skips[0].Detail != "key_disabled" || out.Matched != 2 {
		t.Fatalf("Run Now late provider refusal yielded %+v, %v", out, err)
	}
	assertRunNowScheduleUnchanged(t, sc, fx.row())
	if fx.totalRuns() != 1 || len(fx.ledger(sc.FireEpoch)) != 0 {
		t.Fatal("Run Now touched the scheduled ledger or created a fallback run")
	}
}
