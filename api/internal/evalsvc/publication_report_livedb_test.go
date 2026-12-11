package evalsvc

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/store"
)

func TestPublicationReportLiveDB(t *testing.T) {
	good := newPublicationCIFixture(t, 5*time.Minute)
	ambiguous := newPublicationCIFixture(t, 5*time.Minute)
	ctx := t.Context()
	get := func(f publicationCIFixture) PublicationCIReport {
		t.Helper()
		report, err := f.svc.Report(ctx, f.worker.UserID, f.evalID)
		if err != nil || len(report.Publications) != 1 || report.Publications[0].CIOnLiveTarget == nil ||
			!strings.Contains(report.PublicationCINotice, "between polls") {
			t.Fatalf("report = %+v, err = %v", report, err)
		}
		entry := *report.Publications[0].CIOnLiveTarget
		if report.Publications[0].TrialID != f.trialID || len(entry.Checks) != 1 ||
			entry.Checks[0].AppID != 7 || entry.Checks[0].Name != "unit" ||
			entry.PRID != 100 || entry.PRNumber != 4 || entry.RepositoryID != f.draft.ForgeProjectID ||
			entry.SourceRef != f.draft.SourceRef || entry.TargetRef != f.draft.TargetRef ||
			entry.HeadSHA != f.draft.NeutralSha || entry.BaselineSHA != f.draft.PublishedBaseSha.String {
			t.Fatalf("wrong report coordinates: %+v", entry)
		}
		return entry
	}
	if _, err := good.svc.Report(ctx, ambiguous.worker.UserID, good.evalID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign report: %v", err)
	}
	if check := get(good).Checks[0]; check.Status != "ungraded" || check.CheckRunID != 0 || check.ObservedAt != nil {
		t.Fatalf("before polling: %+v", check)
	}
	if err := good.runtime.pollCI(ctx, good.draft); err != nil {
		t.Fatal(err)
	}
	if check := get(good).Checks[0]; check.Status != "passed" || check.CheckRunID != 99 ||
		check.ObservedBaseSHA != good.draft.PublishedBaseSha.String || check.ObservedAt == nil {
		t.Fatalf("attributed result: %+v", check)
	}

	// The old slug can now name a different repository with the same PR number.
	const historicalURL = "https://github.com/example/old-slug/pull/4"
	if _, err := good.pool.Exec(ctx, "UPDATE eval_publications SET pr_url=$1 WHERE id=$2", historicalURL, good.draft.ID); err != nil {
		t.Fatal(err)
	}
	reportWithHistoricalURL, err := good.svc.Report(ctx, good.worker.UserID, good.evalID)
	if err != nil {
		t.Fatal(err)
	}
	if len(reportWithHistoricalURL.Publications) != 1 {
		t.Fatalf("publication count after seeding historical URL: %d", len(reportWithHistoricalURL.Publications))
	}
	entryWithHistoricalURL := reportWithHistoricalURL.Publications[0]
	rawHistoricalEntry, err := json.Marshal(entryWithHistoricalURL)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawHistoricalEntry), `"draft_url"`) || strings.Contains(string(rawHistoricalEntry), historicalURL) {
		t.Fatalf("report emitted the historical draft link: %s", rawHistoricalEntry)
	}
	if entryWithHistoricalURL.CIOnLiveTarget == nil || entryWithHistoricalURL.CIOnLiveTarget.PRID != 100 ||
		entryWithHistoricalURL.CIOnLiveTarget.PRNumber != 4 || len(entryWithHistoricalURL.CIOnLiveTarget.Checks) != 1 ||
		entryWithHistoricalURL.CIOnLiveTarget.Checks[0].Status != "passed" {
		t.Fatalf("historical link affected draft identity or CI evidence: %s", rawHistoricalEntry)
	}

	run := ambiguous.code.runs[0]
	run.ID++
	ambiguous.code.runs = append(ambiguous.code.runs, run)
	if err := ambiguous.runtime.pollCI(ctx, ambiguous.draft); err != nil {
		t.Fatal(err)
	}
	if check := get(ambiguous).Checks[0]; check.Status != "ungraded" || check.CheckRunID != 0 || check.ObservedAt == nil {
		t.Fatalf("ambiguous result: %+v", check)
	}

	// Older or mismatched observations can have forged coordinate strings.
	// The report can still show the draft baseline and must suppress the observation.
	unsafe := "untrusted\u202e"
	if _, err := good.pool.Exec(ctx, `UPDATE eval_trial_checks SET observed_source_ref=$1, observed_target_ref=$1
		WHERE publication_id=$2`, unsafe, good.draft.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := good.pool.Exec(ctx, `UPDATE eval_publications SET pr_url='https://github.com/example/eval/pull/4?bad=1'
		WHERE id=$1`, good.draft.ID); err != nil {
		t.Fatal(err)
	}
	report, err := good.svc.Report(ctx, good.worker.UserID, good.evalID)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(report)
	if err != nil || strings.Contains(string(raw), unsafe) || strings.Contains(string(raw), "bad=1") ||
		report.Publications[0].CIOnLiveTarget.Checks[0].Status != "ungraded" ||
		report.Publications[0].CIOnLiveTarget.Checks[0].ObservedAt != nil {
		t.Fatalf("unsafe evidence: %s (%v)", raw, err)
	}
	if _, err := good.svc.Report(ctx, good.worker.UserID, uuid.New()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown report: %v", err)
	}
}

func awaitingOf(t *testing.T, f publicationCIFixture, label string, want bool) string {
	t.Helper()
	_, raw := reportWire(t, f.svc, f.worker.UserID, f.evalID)
	wantKey(t, label, raw, awaitingObservationKey, want)
	return raw
}

func TestPublicationReportAwaitingObservationLiveDB(t *testing.T) {
	good := newPublicationCIFixture(t, 5*time.Minute)
	ambiguous := newPublicationCIFixture(t, 5*time.Minute)
	ctx := t.Context()
	awaitingOf(t, good, "before polling", true)
	if err := good.runtime.pollCI(ctx, good.draft); err != nil {
		t.Fatal(err)
	}
	awaitingOf(t, good, "after a matching run", false)

	run := ambiguous.code.runs[0]
	run.ID++
	ambiguous.code.runs = append(ambiguous.code.runs, run)
	if err := ambiguous.runtime.pollCI(ctx, ambiguous.draft); err != nil {
		t.Fatal(err)
	}
	awaitingOf(t, ambiguous, "ambiguous runs stay ungraded and scheduled", true)
}

func TestPublicationReportAwaitingObservationDeadlineLiveDB(t *testing.T) {
	t.Run("expiry inside the grace", func(t *testing.T) {
		f := newPublicationCIFixture(t, 5*time.Minute)
		ctx := t.Context()
		past := time.Now().Add(-2 * time.Second).Truncate(time.Microsecond)
		f.exec(t, `UPDATE eval_publications SET ci_deadline_at=$2, ci_next_poll_at=$2 WHERE id=$1`, f.draft.ID, past)
		awaitingOf(t, f, "before the expired pass", true)
		if !time.Now().Before(past.Add(publicationCIObservationGrace)) {
			t.Fatal("the test ran longer than the observation grace")
		}
		f.runtime.pollDueCI(ctx, nil, true)
		if row := f.currentDraft(t); row.CiNextPollAt.Valid {
			t.Fatalf("expired pass left a poll schedule: %+v", row.CiNextPollAt)
		}
		if got := f.check(t); got.State != "no_evidence" {
			t.Fatalf("expired pass state = %s", got.State)
		}
		awaitingOf(t, f, "after the expired pass", false)
		if !time.Now().Before(past.Add(publicationCIObservationGrace)) {
			t.Fatal("the final read ran after the observation grace; the absence may come from the cutoff")
		}
	})
	t.Run("expired beyond the grace", func(t *testing.T) {
		f := newPublicationCIFixture(t, 2*time.Hour)
		awaitingOf(t, f, "before the expired pass", false)
		f.runtime.pollDueCI(t.Context(), nil, true)
		awaitingOf(t, f, "after the expired pass", false)
	})
}

func TestPublicationReportAwaitingObservationRevokedLiveDB(t *testing.T) {
	t.Run("row revoked", func(t *testing.T) {
		f := newPublicationCIFixture(t, 5*time.Minute)
		f.exec(t, `UPDATE eval_publications SET authority_revoked_at=now() WHERE id=$1`, f.draft.ID)
		awaitingOf(t, f, "revoked row", false)
	})
	t.Run("settings cancelled", func(t *testing.T) {
		f := newPublicationCIFixture(t, 5*time.Minute)
		f.exec(t, `UPDATE eval_publication_settings SET cancelled_at=now() WHERE eval_id=$1`, f.evalID)
		awaitingOf(t, f, "cancelled settings", false)
	})
	t.Run("authority revoked", func(t *testing.T) {
		f := newPublicationCIFixture(t, 5*time.Minute)
		if err := f.q.RevokeEvalPublicationAuthority(t.Context(), store.RevokeEvalPublicationAuthorityParams{
			EvalID: f.evalID, OwnerUserID: f.worker.UserID,
		}); err != nil {
			t.Fatal(err)
		}
		report, raw := reportWire(t, f.svc, f.worker.UserID, f.evalID)
		wantKey(t, "revoked authority", raw, awaitingObservationKey, false)
		if report.PublicationReason != "authority_revoked" {
			t.Fatalf("reason = %q", report.PublicationReason)
		}
	})
	t.Run("revoked and cleanup pending", func(t *testing.T) {
		f := newPublicationCIFixture(t, 5*time.Minute)
		if err := f.q.RevokeEvalPublicationAuthority(t.Context(), store.RevokeEvalPublicationAuthorityParams{
			EvalID: f.evalID, OwnerUserID: f.worker.UserID,
		}); err != nil {
			t.Fatal(err)
		}
		f.exec(t, `UPDATE eval_publications SET stage=$2 WHERE id=$1`, f.draft.ID, pubCleanup)
		report, raw := reportWire(t, f.svc, f.worker.UserID, f.evalID)
		if len(report.Publications) != 1 || report.Publications[0].Stage != pubCleanup {
			t.Fatalf("publications = %+v", report.Publications)
		}
		wantKey(t, "cleanup pending", raw, awaitingObservationKey, false)
		wantKey(t, "cleanup pending", raw, reservationPendingKey, false)
	})
}

func TestPublicationReportAwaitingObservationLegacyLiveDB(t *testing.T) {
	legacy := func(t *testing.T) publicationCIFixture {
		t.Helper()
		f := newPublicationCIFixture(t, 5*time.Minute)
		f.exec(t, `UPDATE eval_publications SET ci_next_poll_at=NULL, ci_deadline_at=NULL WHERE id=$1`, f.draft.ID)
		return f
	}
	dropChecks := func(t *testing.T, f publicationCIFixture) {
		t.Helper()
		f.exec(t, `DELETE FROM eval_trial_checks WHERE publication_id=$1`, f.draft.ID)
	}
	dropBase := func(t *testing.T, f publicationCIFixture) {
		t.Helper()
		f.exec(t, `UPDATE eval_publications SET published_base_sha=NULL WHERE id=$1`, f.draft.ID)
	}
	t.Run("existing pending row", func(t *testing.T) {
		awaitingOf(t, legacy(t), "legacy pending", true)
	})
	t.Run("tick observes the run", func(t *testing.T) {
		f := legacy(t)
		awaitingOf(t, f, "before tick", true)
		f.runtime.tickCI(t.Context())
		awaitingOf(t, f, "after tick", false)
	})
	t.Run("no rows and no base never schedules", func(t *testing.T) {
		f := legacy(t)
		dropChecks(t, f)
		dropBase(t, f)
		awaitingOf(t, f, "before tick", false)
		f.runtime.tickCI(t.Context())
		awaitingOf(t, f, "after tick", false)
		if row := f.currentDraft(t); row.CiNextPollAt.Valid {
			t.Fatalf("tick scheduled an unschedulable row: %+v", row.CiNextPollAt)
		}
	})
	t.Run("no rows with a base schedules", func(t *testing.T) {
		f := legacy(t)
		dropChecks(t, f)
		awaitingOf(t, f, "before tick", true)
		f.runtime.tickCI(t.Context())
		// ScheduleEvalPublicationCI sets the deadline either way; only a
		// scheduled row is polled, which advances the poll count.
		if row := f.currentDraft(t); !row.CiDeadlineAt.Valid || row.CiPollCount == 0 {
			t.Fatalf("tick did not schedule and poll the legacy row: deadline=%v polls=%d", row.CiDeadlineAt, row.CiPollCount)
		}
	})
	t.Run("pending row without a base", func(t *testing.T) {
		f := legacy(t)
		dropBase(t, f)
		awaitingOf(t, f, "pending row", true)
	})
	t.Run("beyond the window and grace", func(t *testing.T) {
		f := legacy(t)
		created := time.Now().Add(-2 * time.Hour).Truncate(time.Microsecond)
		f.exec(t, `UPDATE eval_publications SET review_expires_at=$2::timestamptz+make_interval(secs=>review_lifetime_seconds)
			WHERE id=$1`, f.draft.ID, created)
		awaitingOf(t, f, "past the window", false)
	})
}
