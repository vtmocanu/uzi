package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

func (f scheduleFixture) seedScheduleProvider(t *testing.T, name string) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	p, err := f.h.q.InsertModelProvider(ctx, store.InsertModelProviderParams{
		OwnerUserID: f.owner.ID, Name: name, Engine: "claude",
	})
	if err != nil {
		t.Fatal(err)
	}
	err = f.h.q.InsertModelProviderRevision(ctx, store.InsertModelProviderRevisionParams{
		ProviderID: p.ID, Revision: 1, Protocol: "anthropic_messages", AuthStyle: "bearer", BaseUrl: effProviderBase,
		ModelMap: []byte(`{"opus":{"model":"gw-opus"},"sonnet":{"model":"gw-sonnet"},"haiku":{"model":"gw-haiku"}}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	boxed := mustSealT(ctx, t, f.h.box, []byte("schedule-gateway-material-"+name))
	_, err = f.h.q.InsertProviderKeySecret(ctx, store.InsertProviderKeySecretParams{
		UserID: f.owner.ID, Label: name, Ciphertext: boxed, SealedWith: "master",
		ProviderID: pgtype.UUID{Bytes: p.ID, Valid: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := workersvc.New(f.h.q, f.h.box, workersvc.Params{
		CustodyHoldLimit: defaultCustodyLimit(), ProviderAllowedBaseURLs: []string{effProviderBase},
	})
	svc.SetTxBeginner(f.pool)
	f.h.wsvc = svc
	return p.ID
}

func (f scheduleFixture) patchScheduleProviderTest(t *testing.T, id, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := userReq(http.MethodPatch, "/api/schedules/"+id, body, f.owner.ID, map[string]string{"id": id})
	res := httptest.NewRecorder()
	f.h.PatchSchedule(res, req)
	return res
}

func TestScheduleProviderRollbackBlockersLiveDB(t *testing.T) {
	ctx := context.Background()
	f := newScheduleFixture(ctx, t)
	provider := f.seedScheduleProvider(t, "roll-back-gateway")
	doc, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "scheduling.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, section, ok := strings.Cut(string(doc), "## Rolling back the API image")
	if !ok {
		t.Fatal("rollback procedure not found")
	}
	_, code, ok := strings.Cut(section, "```sql\n")
	if !ok {
		t.Fatal("rollback query not found")
	}
	query, _, ok := strings.Cut(code, "```")
	if !ok {
		t.Fatal("rollback query closing fence not found")
	}
	type blocker struct {
		repo     uuid.UUID
		target   string
		enabled  bool
		mode     string
		provider pgtype.UUID
	}
	expected := make(map[string]blocker)
	var clearID string
	for _, target := range []string{"issue", "sweep"} {
		field := `"issue_iid":7`
		if target == "sweep" {
			field = `"labels":["ready"]`
		}
		for _, val := range []string{provider.String(), "none", ""} {
			choice := ""
			if val != "" {
				choice = fmt.Sprintf(`,"provider":%q`, val)
			}
			body := fmt.Sprintf(`{"target":%q,%s,"timing":"recurring","cron_expr":"0 2 * * *","enabled":false%s}`, target, field, choice)
			dto, status := f.createSchedule(t, f.owner.ID, f.repoID, body)
			if status != http.StatusCreated {
				t.Fatalf("create %s with choice %q: status %d", target, val, status)
			}
			if val == "" {
				continue
			}
			b := blocker{repo: f.repoID, target: target, mode: "vendor_only"}
			if val != "none" {
				b.mode, b.provider = "named", pgtype.UUID{Bytes: provider, Valid: true}
			}
			expected[dto.ID] = b
			if target == "issue" && val == provider.String() {
				clearID = dto.ID
			}
			if target == "sweep" && val == "none" {
				mustExecT(ctx, t, f.pool, `UPDATE run_schedules SET next_fire_at=NULL WHERE id=$1`, dto.ID)
			}
		}
	}
	assertBlockers := func() {
		t.Helper()
		rows, err := f.pool.Query(ctx, query)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		actual := make(map[string]blocker)
		for rows.Next() {
			var id, owner uuid.UUID
			var b blocker
			if err := rows.Scan(&id, &owner, &b.repo, &b.target, &b.enabled, &b.mode, &b.provider); err != nil {
				t.Fatal(err)
			}
			if owner == f.owner.ID {
				actual[id.String()] = b
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(actual, expected) {
			t.Fatalf("documented blockers = %v; want %v", actual, expected)
		}
	}
	assertBlockers()
	if res := f.patchScheduleProviderTest(t, clearID, `{"provider":null}`); res.Code != http.StatusOK {
		t.Fatalf("clear: %d %s", res.Code, res.Body.String())
	}
	delete(expected, clearID)
	assertBlockers()
	cur, err := f.h.q.GetRunSchedule(ctx, uuid.MustParse(clearID))
	if err != nil || cur.Enabled || cur.ProviderChoiceMode.Valid || cur.ProviderChoiceID.Valid {
		t.Fatalf("clear lost disabled inheritance row: enabled=%v mode=%v provider=%v error=%v", cur.Enabled, cur.ProviderChoiceMode, cur.ProviderChoiceID, err)
	}
}

func TestScheduleProviderOverdueEditLiveDB(t *testing.T) {
	ctx := context.Background()
	f := newScheduleFixture(ctx, t)
	p := f.seedScheduleProvider(t, "once-gateway")
	for _, repeat := range []bool{false, true} {
		future := time.Now().UTC().Truncate(time.Second).Add(time.Hour)
		dto, status := f.createSchedule(t, f.owner.ID, f.repoID, fmt.Sprintf(`{"target":"sweep","labels":["ready","reviewed"],"timing":"once","run_at":%q,"max_issues":3,"model":"sonnet"}`, future.Format(time.RFC3339)))
		if status != http.StatusCreated {
			t.Fatalf("create: %d", status)
		}
		id := uuid.MustParse(dto.ID)
		overdue := future.Add(-2 * time.Hour)
		mustExecT(ctx, t, f.pool, `UPDATE run_schedules SET run_at=$2,next_fire_at=$2 WHERE id=$1`, id, overdue)
		before, err := f.h.q.GetRunSchedule(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.h.q.InsertOnceFireHeader(ctx, store.InsertOnceFireHeaderParams{ScheduleID: id, FireEpoch: before.FireEpoch, EffectiveCap: pgtype.Int4{Int32: 2, Valid: true}}); err != nil {
			t.Fatal(err)
		}
		runID := uuid.New()
		if err := f.h.q.InsertOnceFireRun(ctx, store.InsertOnceFireRunParams{
			ScheduleID: id, FireEpoch: before.FireEpoch, RepoID: f.repoID, IssueIid: 7,
			IssueTitle: "accepted candidate", RunUuid: runID,
		}); err != nil {
			t.Fatal(err)
		}
		body := fmt.Sprintf(`{"provider":%q}`, p.String())
		if repeat {
			body = fmt.Sprintf(`{"provider":%q,"run_at":%q}`, p.String(), overdue.Format(time.RFC3339))
		}
		if res := f.patchScheduleProviderTest(t, dto.ID, body); res.Code != http.StatusOK {
			t.Fatalf("repair: %d %s", res.Code, res.Body.String())
		}
		after, err := f.h.q.GetRunSchedule(ctx, id)
		if err != nil || after.Status != before.Status || after.Model != before.Model || after.MaxIssues != before.MaxIssues ||
			after.FireEpoch != before.FireEpoch || !after.NextFireAt.Time.Equal(before.NextFireAt.Time) ||
			uuid.UUID(after.ProviderChoiceID.Bytes) != p || after.DispatchRevision != before.DispatchRevision+1 {
			t.Fatalf("repair changed the stored occurrence or lost the choice: status %s, model %v, cap %v, epoch %d, due %v, err %v",
				after.Status, after.Model, after.MaxIssues, after.FireEpoch, after.NextFireAt, err)
		}
		cap, err := f.h.q.GetOnceFireCap(ctx, store.GetOnceFireCapParams{ScheduleID: id, FireEpoch: after.FireEpoch})
		if err != nil || !cap.Valid || cap.Int32 != 2 {
			t.Fatalf("stored fire cap = %v, %v", cap, err)
		}
		changed := f.patchScheduleProviderTest(t, dto.ID, `{"provider":"none","labels":["different"]}`)
		if changed.Code != http.StatusUnprocessableEntity || !strings.Contains(changed.Body.String(), "run_at must be in the future") {
			t.Fatalf("overdue selector edit: %d %s", changed.Code, changed.Body.String())
		}
		reordered := f.patchScheduleProviderTest(t, dto.ID, `{"provider":null,"labels":["reviewed","ready"]}`)
		if reordered.Code != http.StatusOK {
			t.Fatalf("equivalent selector repair: %d %s", reordered.Code, reordered.Body.String())
		}
		repaired, err := f.h.q.GetRunSchedule(ctx, id)
		if err != nil || repaired.FireEpoch != after.FireEpoch || repaired.Status != after.Status ||
			!repaired.NextFireAt.Time.Equal(after.NextFireAt.Time) || repaired.ProviderChoiceMode.Valid || repaired.ProviderChoiceID.Valid {
			t.Fatalf("equivalent selector repair changed the occurrence: epoch=%d status=%s due=%v mode=%v error=%v",
				repaired.FireEpoch, repaired.Status, repaired.NextFireAt, repaired.ProviderChoiceMode, err)
		}
		starts, err := f.h.q.ListOnceFireProgress(ctx, store.ListOnceFireProgressParams{ScheduleID: id, FireEpoch: repaired.FireEpoch})
		if err != nil || len(starts) != 1 || starts[0].IssueIid != 7 || starts[0].RunUuid != runID {
			t.Fatalf("equivalent selector repair lost the ledger start: %v, %v", starts, err)
		}
	}
}

func TestScheduleProviderOverdueIssueRetargetLiveDB(t *testing.T) {
	ctx := context.Background()
	f := newScheduleFixture(ctx, t)
	provider := f.seedScheduleProvider(t, "once-issue-gateway")
	future := time.Now().UTC().Truncate(time.Second).Add(time.Hour)
	dto, status := f.createSchedule(t, f.owner.ID, f.repoID, fmt.Sprintf(
		`{"target":"issue","issue_iid":7,"timing":"once","run_at":%q}`, future.Format(time.RFC3339)))
	if status != http.StatusCreated {
		t.Fatalf("create: %d", status)
	}
	id := uuid.MustParse(dto.ID)
	overdue := future.Add(-2 * time.Hour)
	mustExecT(ctx, t, f.pool, `UPDATE run_schedules SET run_at=$2,next_fire_at=$2 WHERE id=$1`, id, overdue)
	load := func() store.RunSchedule {
		t.Helper()
		row, err := f.h.q.GetRunSchedule(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return row
	}
	before := load()
	if err := f.h.q.InsertOnceFireHeader(ctx, store.InsertOnceFireHeaderParams{
		ScheduleID: id, FireEpoch: before.FireEpoch, EffectiveCap: pgtype.Int4{Int32: 1, Valid: true},
	}); err != nil {
		t.Fatal(err)
	}
	oldRun := uuid.New()
	if err := f.h.q.InsertOnceFireRun(ctx, store.InsertOnceFireRunParams{
		ScheduleID: id, FireEpoch: before.FireEpoch, RepoID: f.repoID, IssueIid: 7,
		IssueTitle: "original issue", WebUrl: "https://forge.example/issues/7", RunUuid: oldRun,
	}); err != nil {
		t.Fatal(err)
	}

	for _, body := range []string{
		fmt.Sprintf(`{"provider":%q,"issue_iid":7}`, provider.String()),
		fmt.Sprintf(`{"provider":%q,"issue_iid":7,"run_at":%q}`, provider.String(), overdue.Format(time.RFC3339)),
	} {
		if res := f.patchScheduleProviderTest(t, dto.ID, body); res.Code != http.StatusOK {
			t.Fatalf("same-issue repair: %d %s", res.Code, res.Body.String())
		}
	}
	assertOldOccurrence := func(row store.RunSchedule) {
		t.Helper()
		if row.IssueIid != before.IssueIid || row.FireEpoch != before.FireEpoch || row.Status != before.Status ||
			!row.NextFireAt.Valid || !row.NextFireAt.Time.Equal(overdue) || !row.RunAt.Time.Equal(overdue) ||
			!row.ProviderChoiceID.Valid || uuid.UUID(row.ProviderChoiceID.Bytes) != provider {
			t.Fatalf("original occurrence changed: issue=%v epoch=%d status=%s due=%v run_at=%v provider=%v",
				row.IssueIid, row.FireEpoch, row.Status, row.NextFireAt, row.RunAt, row.ProviderChoiceID)
		}
	}
	assertOldOccurrence(load())
	for _, body := range []string{
		`{"provider":"none","issue_iid":8}`,
		fmt.Sprintf(`{"provider":"none","issue_iid":8,"run_at":%q}`, overdue.Format(time.RFC3339)),
	} {
		res := f.patchScheduleProviderTest(t, dto.ID, body)
		if res.Code != http.StatusUnprocessableEntity || !strings.Contains(res.Body.String(), "run_at must be in the future") {
			t.Fatalf("overdue retarget %s: %d %s", body, res.Code, res.Body.String())
		}
		assertOldOccurrence(load())
	}

	res := f.patchScheduleProviderTest(t, dto.ID, fmt.Sprintf(`{"provider":"none","issue_iid":8,"run_at":%q}`, future.Format(time.RFC3339)))
	if res.Code != http.StatusOK {
		t.Fatalf("future retarget: %d %s", res.Code, res.Body.String())
	}
	after := load()
	if !after.IssueIid.Valid || after.IssueIid.Int64 != 8 || after.FireEpoch != before.FireEpoch+1 ||
		!after.NextFireAt.Valid || !after.NextFireAt.Time.Equal(future) || after.ProviderChoiceMode.String != "vendor_only" {
		t.Fatalf("retarget did not create a new occurrence: issue=%v epoch=%d due=%v mode=%v",
			after.IssueIid, after.FireEpoch, after.NextFireAt, after.ProviderChoiceMode)
	}
	newRuns, err := f.h.q.CountOnceFireRuns(ctx, store.CountOnceFireRunsParams{ScheduleID: id, FireEpoch: after.FireEpoch})
	if err != nil || newRuns != 0 {
		t.Fatalf("new occurrence has %d admitted runs, error %v", newRuns, err)
	}
	oldRuns, err := f.h.q.ListOnceFireProgress(ctx, store.ListOnceFireProgressParams{ScheduleID: id, FireEpoch: before.FireEpoch})
	if err != nil || len(oldRuns) != 1 || oldRuns[0].IssueIid != 7 || oldRuns[0].RunUuid != oldRun {
		t.Fatalf("original occurrence ledger = %v, error %v", oldRuns, err)
	}
}

func TestScheduleRepointRevalidatesStoredProviderLiveDB(t *testing.T) {
	ctx := context.Background()
	f := newScheduleFixture(ctx, t)
	provider := f.seedScheduleProvider(t, "repoint-gateway")
	dest := f.insertRepo(ctx, t, f.owner, 2, "g/repoint")
	dto, status := f.createSchedule(t, f.owner.ID, f.repoID, fmt.Sprintf(
		`{"target":"sweep","timing":"recurring","cron_expr":"0 2 * * *","provider":%q}`, provider.String()))
	if status != http.StatusCreated {
		t.Fatalf("create: %d", status)
	}
	mustExecT(ctx, t, f.pool, `UPDATE user_secrets SET disabled_at=now() WHERE user_id=$1 AND provider_id=$2`, f.owner.ID, provider)
	res := f.patchScheduleProviderTest(t, dto.ID, fmt.Sprintf(`{"repo_id":%q}`, dest.String()))
	if res.Code != http.StatusConflict || !strings.Contains(res.Body.String(), "provider_source_unusable") {
		t.Fatalf("repoint with disabled saved provider: %d %s", res.Code, res.Body.String())
	}
	got, status := f.getSchedule(t, f.owner.ID, dto.ID)
	if status != http.StatusOK || got.RepoID != f.repoID.String() || got.Provider == nil || *got.Provider != provider.String() {
		t.Fatalf("after refused repoint: status=%d repo=%s provider=%v", status, got.RepoID, got.Provider)
	}
}

func TestScheduleProviderChoicePatchLiveDB(t *testing.T) {
	ctx := context.Background()
	f := newScheduleFixture(ctx, t)
	provider := f.seedScheduleProvider(t, "patch-gateway")
	sweep, status := f.createSchedule(t, f.owner.ID, f.repoID, `{"target":"sweep","labels":["ready"],"timing":"recurring","cron_expr":"0 2 * * *","provider":"patch-gateway"}`)
	if status != http.StatusCreated || sweep.Provider == nil || *sweep.Provider != provider.String() {
		t.Fatalf("create named sweep: %d", status)
	}
	for _, tc := range []struct{ body, want string }{
		{`{"cron_expr":"0 3 * * *"}`, provider.String()},
		{`{"provider":" NoNe "}`, "none"},
		{`{"provider":null}`, ""},
	} {
		res := f.patchScheduleProviderTest(t, sweep.ID, tc.body)
		if res.Code != http.StatusOK {
			t.Fatalf("PATCH %s: %d %s", tc.body, res.Code, res.Body.String())
		}
		row, err := f.h.q.GetRunSchedule(ctx, uuid.MustParse(sweep.ID))
		if err != nil {
			t.Fatal(err)
		}
		var got string
		if choice := scheduleProviderValue(row); choice != nil {
			got = *choice
		}
		if got != tc.want {
			t.Fatalf("choice after %s = %q, want %q", tc.body, got, tc.want)
		}
	}
	for _, target := range []string{"prompt", "ci_watch", "self_improve"} {
		for _, value := range []string{"null", `"none"`, fmt.Sprintf("%q", provider.String())} {
			body := fmt.Sprintf(`{"target":%q,"prompt":"a prompt","timing":"recurring","cron_expr":"0 2 * * *","provider":%s}`, target, value)
			if _, status := f.createSchedule(t, f.owner.ID, f.repoID, body); status < 400 || status >= 500 {
				t.Fatalf("unsupported create %s with %s: %d", target, value, status)
			}
		}
	}
	prompt, status := f.createSchedule(t, f.owner.ID, f.repoID, `{"target":"prompt","prompt":"an instruction","timing":"recurring","cron_expr":"0 2 * * *"}`)
	if status != http.StatusCreated {
		t.Fatalf("create prompt: %d", status)
	}
	for _, body := range []string{`{"provider":null}`, `{"provider":"none"}`, `{"provider":"patch-gateway"}`} {
		res := f.patchScheduleProviderTest(t, prompt.ID, body)
		if res.Code != http.StatusBadRequest || !strings.Contains(res.Body.String(), "provider_schedule_target_unsupported") {
			t.Fatalf("unsupported PATCH %s: %d %s", body, res.Code, res.Body.String())
		}
	}
}

type scheduleProviderLabelForge struct {
	effForge
	label string
}

func (f scheduleProviderLabelForge) GetIssue(ctx context.Context, project, iid int64) (forge.Issue, error) {
	issue, err := f.effForge.GetIssue(ctx, project, iid)
	issue.Labels = []string{f.label}
	return issue, err
}

func seedSchedulePreviewIssue(f *effFix, label string) int64 {
	f.t.Helper()
	f.iid++
	f.exec(`INSERT INTO issues (id, repo_id, forge_issue_iid, title, state, labels, web_url, has_prd_link, forge_updated_at, synced_at)
		VALUES ($1, $2, $3, 'preview issue', 'opened', jsonb_build_array($4::text), 'https://forge.e2e/i', false, now(), now())`,
		uuid.New(), f.repo, f.iid, label)
	f.h.wsvc.SetForges(sweepGateBuilder{f: scheduleProviderLabelForge{label: label}})
	return f.iid
}

func TestVendorSchedulePreviewSeparatesSaveAndFireHarnessLiveDB(t *testing.T) {
	f := newEffFix(t, nil)
	f.bothUsable(10, 10)
	f.leadTemplate("opus", "")
	const auto = `,"credential_override":{"mode":"auto"}`

	f.policy("codex", false)
	claudeIssue := seedSchedulePreviewIssue(f, "harness::claude")
	fields := fmt.Sprintf(`"target":"issue","issue_iid":%d,"provider":"none"`, claudeIssue)
	save := `{` + fields + `,"timing":"recurring","cron_expr":"0 2 * * *"`
	draft := fmt.Sprintf(`{%s,"repo_id":%q`, fields, f.repo.String())
	if _, code, body := f.saveSchedule(save + auto + `}`); code != http.StatusUnprocessableEntity ||
		!strings.Contains(body, "a credential override is not supported on the codex harness") {
		t.Fatalf("save with default Codex and auto: %d %s", code, body)
	}
	dto, body := f.schedulePreview(draft + auto + `}`)
	wantRefusal(t, dto, body, "credential_override_harness_unsupported")
	if dto.Harness != nil {
		t.Fatalf("save refusal should precede fire prediction: %s", body)
	}

	dto, body = f.schedulePreview(draft + `}`)
	if dto.Refusal != nil {
		t.Fatalf("fire prediction without override: %s", body)
	}
	wantHarness(t, dto.Harness, "claude", "schedule_pin")

	f.policy("claude", false)
	codexIssue := seedSchedulePreviewIssue(f, "harness::codex")
	id, code, saved := f.saveSchedule(fmt.Sprintf(
		`{"target":"issue","issue_iid":%d,"provider":"none","timing":"recurring","cron_expr":"0 2 * * *"%s}`, codexIssue, auto))
	if code != http.StatusCreated {
		t.Fatalf("save with default Claude and auto: %d %s", code, saved)
	}
	// Resubmit the explicit override to exercise the save step as well as the
	// fire step. A save refusal would have no harness.
	dto, body = f.schedulePreview(fmt.Sprintf(`{"schedule_id":%q%s}`, id, auto))
	wantRefusal(t, dto, body, "codex_override_conflict")
	wantHarness(t, dto.Harness, "codex", "schedule_pin")
}

func TestVendorSchedulePreviewOnceDisabledPinPrecedesLabelConflictLiveDB(t *testing.T) {
	f := newEffFix(t, nil)
	f.anthropic()
	pin := f.addToken(uuid.New(), "once-vendor-pin", false)
	iid := seedSchedulePreviewIssue(f, "harness::codex")
	id, code, saved := f.saveSchedule(fmt.Sprintf(
		`{"target":"issue","issue_iid":%d,"provider":"none","timing":"once","run_at":%q,"harness":"claude","credential_override":{"mode":"pinned","secret_id":%q}}`,
		iid, time.Now().UTC().Add(time.Hour).Format(time.RFC3339), pin.String()))
	if code != http.StatusCreated {
		t.Fatalf("save vendor-only once issue: %d %s", code, saved)
	}
	request := fmt.Sprintf(`{"schedule_id":%q}`, id)
	dto, body := f.schedulePreview(request)
	wantRefusal(t, dto, body, "harness_label_conflict")

	f.exec(`UPDATE user_secrets SET disabled_at=now() WHERE id=$1`, pin)
	dto, body = f.schedulePreview(request)
	wantRefusal(t, dto, body, "credential_disabled")
	if dto.Harness != nil {
		t.Fatalf("conflicting label must leave the fire harness unresolved: %s", body)
	}
	f.exec(`UPDATE run_schedules SET run_at=now()-interval '1 minute', next_fire_at=now()-interval '1 minute' WHERE id=$1`, id)
	f.assertOnceHeldAsCredentialDisabled(id)

	dto, body = f.schedulePreview(fmt.Sprintf(`{"schedule_id":%q,"provider":%q}`, id, uuid.NewString()))
	wantRefusal(t, dto, body, "provider_not_found")
}

func TestNamedSchedulePreviewAcceptsTokenInheritanceLiveDB(t *testing.T) {
	f := newScheduleFixture(context.Background(), t)
	id := f.seedScheduleProvider(t, "preview-gateway")
	for _, inherit := range []string{"null", `{"mode":"inherit"}`} {
		body := fmt.Sprintf(`{"target":"sweep","repo_id":%q,"provider":%q,"model":"sonnet","override_subagent_model":true,"credential_override":%s}`, f.repoID.String(), id.String(), inherit)
		res := httptest.NewRecorder()
		f.h.PreviewScheduleSettings(res, userReq(http.MethodPost, "/api/me/effective-settings/schedule-preview", body, f.owner.ID, nil))
		if res.Code != http.StatusOK {
			t.Fatalf("preview = %d: %s", res.Code, res.Body.String())
		}
		var dto apitypes.ScheduleSettingsPreviewDTO
		if err := json.Unmarshal(res.Body.Bytes(), &dto); err != nil {
			t.Fatal(err)
		}
		if dto.Provider == nil || dto.Provider.ID != id.String() || dto.Refusal != nil ||
			dto.Subagents == nil || dto.Subagents.Mode != "follow_lead" {
			t.Fatalf("named provider and inheritance preview = %s", res.Body.String())
		}
	}
}
