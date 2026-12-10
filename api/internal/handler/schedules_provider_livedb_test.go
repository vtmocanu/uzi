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
		dto, status := f.createSchedule(t, f.owner.ID, f.repoID, fmt.Sprintf(`{"target":"sweep","labels":["ready"],"timing":"once","run_at":%q,"max_issues":3,"model":"sonnet"}`, future.Format(time.RFC3339)))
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
		{`{"provider":"none"}`, "none"},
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
