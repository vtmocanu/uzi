package evalsvc

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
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
