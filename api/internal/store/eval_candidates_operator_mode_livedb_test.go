package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4900 against real Postgres: an eval's Claude candidate and reviewer pins may freeze an
// organization-funded (operator_key) binding. The candidate mode CHECK widens (added NOT VALID by one
// migration, validated by the next) and each guarded Down refuses while organization-funded eval state
// exists; AdmitEvalTrial dispatches on the frozen mode; AdmitLeadEvalGrade writes the pin's mode onto
// the grade run; and the documented pre-rollback check finds every blocker. Every test stands its own
// isolated database. Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres; run via
// ./e2e/run-store-it.sh.

// The migrations are found by name, not by number: the numbers are renumbered at landing.
const (
	evalCandidatesOperatorModeMigration         = "eval_candidates_operator_mode"
	evalCandidatesOperatorModeValidateMigration = "validate_eval_candidates_operator_mode"
	evalCandidatesModeCheck                     = "eval_candidates_provider_key_mode_check"
)

// evalOpDB is an isolated database with one user, forge connection and repo, and raw-SQL builders for the
// eval rows these tests need. The builders name only columns that exist at 00603 and before, so they work
// against a database migrated to any version a Down test stops at.
type evalOpDB struct {
	t     *testing.T
	ctx   context.Context
	dsn   string
	pool  *pgxpool.Pool
	q     *store.Queries
	owner uuid.UUID
	repo  uuid.UUID
}

// newEvalOpDB stands the database up. Version 0 clones the head template (a test of the current schema);
// any other version migrates a fresh database to exactly that version (a migration test).
func newEvalOpDB(t *testing.T, prefix string, version int64) *evalOpDB {
	t.Helper()
	if version == 0 {
		ctx, dsn := standHeadQueryDB(t, prefix)
		return newEvalOpDBAt(ctx, t, dsn, openSharedPool(ctx, t, dsn))
	}
	ctx, dsn, pool := sharedDB(t, prefix, version)
	return newEvalOpDBAt(ctx, t, dsn, pool)
}

func newEvalOpDBAt(ctx context.Context, t *testing.T, dsn string, pool *pgxpool.Pool) *evalOpDB {
	t.Helper()
	d := &evalOpDB{t: t, ctx: ctx, dsn: dsn, pool: pool, q: store.New(pool)}
	d.owner, _ = newProductUser(ctx, t, pool)
	d.repo = d.newRepo(d.owner)
	return d
}

// evalOpVersions holds one migrated database per goose version as a template, so a test that needs many
// databases at the same old version pays for each migration once and clones it (a database that is
// migrated again for every case costs seconds each). The templates are dropped with the test that made
// them, after its subtests.
type evalOpVersions map[int64]ownedStoreTestDB

func newEvalOpVersions(t *testing.T, versions ...int64) evalOpVersions {
	t.Helper()
	adminDSN := liveStoreTestDSN(t)
	ctx := context.Background()
	out := evalOpVersions{}
	for _, version := range versions {
		tpl, err := createOwnedStoreTestDB(ctx, adminDSN, "evop_tpl_", "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := tpl.drop(ctx); err != nil {
				t.Logf("cleanup: %v", err)
			}
		})
		migrateTo(ctx, t, tpl.dsn, version)
		admin, err := store.OpenPool(ctx, adminDSN)
		if err != nil {
			t.Fatal(err)
		}
		// Sealed like the head template: clones are allowed, work on the template itself is not.
		_, err = admin.Exec(ctx, "ALTER DATABASE "+pgx.Identifier{tpl.name}.Sanitize()+" ALLOW_CONNECTIONS false")
		admin.Close()
		if err != nil {
			t.Fatalf("seal the version %d template: %v", version, err)
		}
		out[version] = tpl
	}
	return out
}

// db clones the template of version into a database of its own.
func (v evalOpVersions) db(t *testing.T, prefix string, version int64) *evalOpDB {
	t.Helper()
	tpl, ok := v[version]
	if !ok {
		t.Fatalf("no template for version %d", version)
	}
	ctx := context.Background()
	clone, err := createOwnedStoreTestDB(ctx, tpl.adminDSN, prefix, tpl.name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := clone.drop(ctx); err != nil {
			t.Logf("cleanup: %v", err)
		}
	})
	return newEvalOpDBAt(ctx, t, clone.dsn, openSharedPool(ctx, t, clone.dsn))
}

func (d *evalOpDB) newRepo(user uuid.UUID) uuid.UUID {
	d.t.Helper()
	conn, repo := uuid.New(), uuid.New()
	mustExec(d.ctx, d.t, d.pool, `INSERT INTO forge_connections(id,user_id,forge_type,base_url,bot_username,bot_forge_user_id,token_ciphertext) VALUES($1,$2,'github','https://example.com','bot',1,'x')`, conn, user)
	mustExec(d.ctx, d.t, d.pool, `INSERT INTO repos(id,connection_id,forge_project_id,path_with_namespace,web_url,default_branch) VALUES($1,$2,1,'example/evalop','https://example.com/evalop','main')`, repo, conn)
	return repo
}

// eval inserts an eval owned by d.owner. gradeConfig is the grade_config JSON text, "" for NULL. Any status
// other than draft is confirmed (draft, running and grading are the only ones these tests use).
func (d *evalOpDB) eval(status, gradeConfig string) uuid.UUID {
	d.t.Helper()
	id := uuid.New()
	var grade *string
	if gradeConfig != "" {
		grade = &gradeConfig
	}
	mustExec(d.ctx, d.t, d.pool, `INSERT INTO evals (id, owner_user_id, repo_id, idempotency_key, issue_iid, issue_title, issue_body,
		issue_digest, base_sha, max_trials, admission_summary, status, confirmed_at, grade_config)
		VALUES ($1, $2, $3, $4, 42, 'frozen title', 'frozen body', repeat('b', 64), repeat('a', 40), 1, '{}',
		        $5::text, CASE WHEN $5::text = 'draft' THEN NULL ELSE now() END, $6::jsonb)`,
		id, d.owner, d.repo, "key-"+id.String(), status, grade)
	return id
}

// evalCand describes one eval_candidates row. A zero provider means no provider binding at all.
type evalCand struct {
	label, harness string
	provider       uuid.UUID
	revision       int32
	mode           string
	custody        uuid.UUID
	keyRev         int64
	trials         int
}

// candidate inserts the row and returns the database's verdict, so a test can assert a refusal.
func (d *evalOpDB) candidate(evalID uuid.UUID, c evalCand) (uuid.UUID, error) {
	d.t.Helper()
	id := uuid.New()
	if c.harness == "" {
		c.harness = "claude"
	}
	if c.trials == 0 {
		c.trials = 1
	}
	var (
		provider, custody pgtype.UUID
		revision          pgtype.Int4
		mode              pgtype.Text
		keyRev            pgtype.Int8
	)
	if c.provider != uuid.Nil {
		provider = pgtype.UUID{Bytes: c.provider, Valid: true}
		custody = pgtype.UUID{Bytes: c.custody, Valid: true}
		revision = pgtype.Int4{Int32: c.revision, Valid: true}
		mode = pgtype.Text{String: c.mode, Valid: true}
		keyRev = pgtype.Int8{Int64: c.keyRev, Valid: true}
	}
	_, err := d.pool.Exec(d.ctx, `INSERT INTO eval_candidates (id, eval_id, label, harness, model, effort, trials, provider_id,
		provider_revision, provider_key_mode, provider_key_secret_id, provider_key_rev)
		VALUES ($1, $2, $3, $4, 'fixture-model', 'medium', $5, $6, $7, $8, $9, $10)`,
		id, evalID, c.label, c.harness, c.trials, provider, revision, mode, custody, keyRev)
	return id, err
}

func (d *evalOpDB) mustCandidate(evalID uuid.UUID, c evalCand) uuid.UUID {
	d.t.Helper()
	id, err := d.candidate(evalID, c)
	if err != nil {
		d.t.Fatalf("insert candidate %+v: %v", c, err)
	}
	return id
}

func (d *evalOpDB) trial(evalID, candidate uuid.UUID, ordinal int) uuid.UUID {
	d.t.Helper()
	id := uuid.New()
	mustExec(d.ctx, d.t, d.pool, `INSERT INTO eval_trials (id, eval_id, candidate_id, ordinal, base_sha) VALUES ($1, $2, $3, $4, repeat('a', 40))`,
		id, evalID, candidate, ordinal)
	return id
}

// finishTrial makes a trial completed with its usage finalized, as AdmitLeadEvalGrade requires.
func (d *evalOpDB) finishTrial(trial uuid.UUID) {
	d.t.Helper()
	mustExec(d.ctx, d.t, d.pool, `UPDATE eval_trials SET status = 'completed', finished_at = now(), usage_finalized_at = now(),
		usage_snapshot = '{}', cost_status = 'unreported' WHERE id = $1`, trial)
}

// runBinding is a run's provider binding; the zero value is an unbound run.
type runBinding struct {
	provider uuid.UUID
	mode     string
	custody  uuid.UUID
	keyRev   int64
}

func operatorBinding(def uuid.UUID) runBinding {
	return runBinding{provider: def, mode: "operator_key", custody: uuid.New(), keyRev: 1}
}

// run inserts a run of the kind (eval_trial, eval_grade or task) owned by d.owner in the given status.
func (d *evalOpDB) run(kind, status string, b runBinding) uuid.UUID {
	d.t.Helper()
	id := uuid.New()
	var (
		provider, custody pgtype.UUID
		revision          pgtype.Int4
		mode              pgtype.Text
		keyRev            pgtype.Int8
	)
	if b.provider != uuid.Nil {
		provider = pgtype.UUID{Bytes: b.provider, Valid: true}
		custody = pgtype.UUID{Bytes: b.custody, Valid: true}
		revision = pgtype.Int4{Int32: 1, Valid: true}
		mode = pgtype.Text{String: b.mode, Valid: true}
		keyRev = pgtype.Int8{Int64: b.keyRev, Valid: true}
	}
	mustExec(d.ctx, d.t, d.pool, `INSERT INTO runs (id, user_id, repo_id, kind, issue_title, issue_description, report_only, branch,
		harness, status, model_provider_id, model_provider_revision, model_provider_key_mode, model_provider_key_secret_id, model_provider_key_rev)
		VALUES ($1, $2, $3, $4::text, 'title', 'description', $4::text <> 'task', CASE WHEN $4::text = 'task' THEN 'b' END,
		        'claude', $5, $6, $7, $8, $9, $10)`,
		id, d.owner, d.repo, kind, status, provider, revision, mode, custody, keyRev)
	return id
}

// providerKey inserts a user_secrets row that looks like a user's gateway key for the definition: the
// scope is the nil UUID for a shared or organization-funded definition, the owner's id for a personal one.
func (d *evalOpDB) providerKey(def uuid.UUID, scope string, id uuid.UUID, enablementRev int64) {
	d.t.Helper()
	mustExec(d.ctx, d.t, d.pool, `INSERT INTO user_secrets (id, user_id, kind, ciphertext, label, provider_id, provider_scope_id, enablement_rev)
		VALUES ($1, $2, 'anthropic_compatible_key', $3, $4, $5, $6, $7)`,
		id, d.owner, []byte("org-gw-key-"+id.String()), def.String(), def, scope, enablementRev)
}

func (d *evalOpDB) deleteEval(id uuid.UUID) {
	d.t.Helper()
	mustExec(d.ctx, d.t, d.pool, `DELETE FROM evals WHERE id = $1`, id)
}

// frozenState renders every eval candidate row and every grade_config byte, so a refused Down is proved to
// have changed none of the frozen state it guards.
func (d *evalOpDB) frozenState() string {
	d.t.Helper()
	return scalar[string](d.ctx, d.t, d.pool, `SELECT
		COALESCE((SELECT string_agg(row_to_json(c)::text, E'\n' ORDER BY c.id) FROM eval_candidates c), '') || E'\n--\n' ||
		COALESCE((SELECT string_agg(e.id::text || '=' || COALESCE(e.grade_config::text, 'NULL'), E'\n' ORDER BY e.id) FROM evals e), '')`)
}

func (d *evalOpDB) modeCheckDef() string {
	d.t.Helper()
	return scalar[string](d.ctx, d.t, d.pool, `SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid = 'eval_candidates'::regclass AND conname = $1`, evalCandidatesModeCheck)
}

func (d *evalOpDB) modeCheckValidated() bool {
	d.t.Helper()
	return scalar[bool](d.ctx, d.t, d.pool, `SELECT convalidated FROM pg_constraint WHERE conrelid = 'eval_candidates'::regclass AND conname = $1`, evalCandidatesModeCheck)
}

// pinConfig renders a grade_config whose lead pin and cross pin carry the given key modes ("" leaves the
// key out, as a pin frozen before the organization mode did; "-" omits the pin entirely).
func pinConfig(leadMode, crossMode string) string {
	cfg := map[string]any{
		"rubric_version": 1, "max_runs": 2, "endpoint": "https://gw.example.com/anthropic",
		"lead_reviewer":    map[string]any{"harness": "claude", "model": "sonnet", "provider": uuid.NewString()},
		"vendor_secret_id": uuid.NewString(), "vendor_auth_mode": "oauth", "vendor_enablement_rev": 0,
	}
	pin := func(mode string) map[string]any {
		p := map[string]any{"provider_key_secret_id": uuid.NewString(), "provider_key_rev": 1}
		if mode != "" {
			p["provider_key_mode"] = mode
		}
		return p
	}
	if leadMode != "-" {
		for k, v := range pin(leadMode) {
			cfg[k] = v
		}
	}
	if crossMode != "-" {
		cfg["cross_reviewer"] = map[string]any{"harness": "claude", "model": "haiku", "provider": uuid.NewString()}
		cfg["cross_binding"] = pin(crossMode)
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

func evalOpSentinel(m opMigration) string {
	return fmt.Sprintf("refusing to roll back %05d: organization-funded eval state exists (operator_key candidate or reviewer pin); delete those evals before downgrading", m.version)
}

// blockingEval is one kind of organization-funded eval state the Down guards must refuse.
type blockingEval struct {
	name string
	seed func(d *evalOpDB) uuid.UUID
}

var evalOpBlockers = []blockingEval{
	{"operator_key candidate", func(d *evalOpDB) uuid.UUID {
		def := grantsInsertOperatorDef(d.ctx, d.t, d.pool, "opcand-"+uuid.NewString()[:8])
		id := d.eval("draft", "")
		d.mustCandidate(id, evalCand{label: "a", provider: def, revision: 1, mode: "operator_key", custody: uuid.New(), keyRev: 1})
		return id
	}},
	{"operator lead pin on a grader-only eval", func(d *evalOpDB) uuid.UUID {
		id := d.eval("draft", pinConfig("operator_key", "-"))
		d.mustCandidate(id, evalCand{label: "a", provider: uuid.New(), revision: 1, mode: "user_key", custody: uuid.New(), keyRev: 0})
		return id
	}},
	{"operator cross pin with a vendor lead", func(d *evalOpDB) uuid.UUID {
		id := d.eval("draft", crossOnlyPinConfig())
		d.mustCandidate(id, evalCand{label: "a"})
		return id
	}},
}

// crossOnlyPinConfig is a vendor lead (no provider pin at all) with an organization-funded cross pin.
func crossOnlyPinConfig() string {
	raw, err := json.Marshal(map[string]any{
		"rubric_version": 1, "max_runs": 2, "endpoint": "",
		"lead_reviewer":    map[string]any{"harness": "claude", "model": "sonnet"},
		"vendor_secret_id": uuid.NewString(), "vendor_auth_mode": "oauth", "vendor_enablement_rev": 0,
		"cross_reviewer": map[string]any{"harness": "claude", "model": "haiku", "provider": uuid.NewString()},
		"cross_binding": map[string]any{
			"vendor_secret_id": uuid.Nil.String(), "vendor_auth_mode": "", "vendor_enablement_rev": 0,
			"provider_key_mode": "operator_key", "provider_key_secret_id": uuid.NewString(), "provider_key_rev": 1,
		},
	})
	if err != nil {
		panic(err)
	}
	return string(raw)
}

// TestEvalCandidatesOperatorModeDownGuardsLiveDB: each kind of organization-funded eval state makes each
// Down refuse with its own sentinel, changing nothing; once the eval is deleted the Down proceeds, the
// restored CHECK is exactly the pre-00603 one and validated, and the pair re-applies. State that is not
// organization-funded never blocks. The new CHECK keeps operator_key Claude-only.
func TestEvalCandidatesOperatorModeDownGuardsLiveDB(t *testing.T) {
	add := operatorMigration(t, evalCandidatesOperatorModeMigration)
	validate := operatorMigration(t, evalCandidatesOperatorModeValidateMigration)
	if validate.predecessor != add.version {
		t.Fatalf("the validation migration %d does not directly follow %d", validate.version, add.version)
	}
	guards := []struct {
		name string
		m    opMigration
	}{
		{"the validation Down", validate},
		{"the widening Down", add},
	}

	versions := newEvalOpVersions(t, add.predecessor, add.version, validate.version)

	// The CHECK as the version below the widening defines it: the widening's Down must restore exactly it.
	below := versions.db(t, "evcand_below_", add.predecessor)
	wantDef := below.modeCheckDef()
	if !below.modeCheckValidated() {
		t.Fatalf("the CHECK at version %d is not validated", add.predecessor)
	}

	for _, fx := range evalOpBlockers {
		for _, g := range guards {
			t.Run(fx.name+"/"+g.name, func(t *testing.T) {
				d := versions.db(t, "evcand_down_", g.m.version)
				evalID := fx.seed(d)
				before := d.frozenState()

				wantPgError(t, "the guarded Down", store.MigrateDownTo(d.ctx, d.dsn, g.m.predecessor), "P0001", evalOpSentinel(g.m))
				if head := appliedVersion(d.ctx, t, d.pool); head != g.m.version {
					t.Errorf("a refused Down moved the goose head to %d, want %d", head, g.m.version)
				}
				if after := d.frozenState(); after != before {
					t.Errorf("a refused Down changed the frozen eval state:\nbefore:\n%s\nafter:\n%s", before, after)
				}

				d.deleteEval(evalID)
				if err := store.MigrateDownTo(d.ctx, d.dsn, g.m.predecessor); err != nil {
					t.Fatalf("the Down with no organization-funded eval state: %v", err)
				}
				if head := appliedVersion(d.ctx, t, d.pool); head != g.m.predecessor {
					t.Fatalf("head after the Down = %d, want %d", head, g.m.predecessor)
				}
				probe := d.eval("draft", "")
				operatorCand := evalCand{label: "a", provider: uuid.New(), revision: 1, mode: "operator_key", custody: uuid.New(), keyRev: 1}
				if g.m == add {
					// The widening is gone: the restored CHECK is the original, validated, and admits user_key only.
					if got := d.modeCheckDef(); got != wantDef {
						t.Errorf("restored CHECK = %s, want the pre-widening %s", got, wantDef)
					}
					if !d.modeCheckValidated() {
						t.Error("the restored mode CHECK is not validated")
					}
					_, err := d.candidate(probe, operatorCand)
					wantViolation(t, "an operator_key candidate under the restored CHECK", err, "23514", evalCandidatesModeCheck)
				} else if _, err := d.candidate(probe, operatorCand); err != nil {
					// The validation Down is a guarded no-op: the widened CHECK stays.
					t.Errorf("the validation Down narrowed the CHECK: %v", err)
				}
				d.deleteEval(probe) // leave no organization-funded state behind for the bounce below

				// The pair applies again, and a second Down and Up bounce as cleanly as the first.
				for _, step := range []struct {
					what string
					do   func() error
				}{
					{"Up", func() error { return store.MigrateTo(d.ctx, d.dsn, g.m.version) }},
					{"Down", func() error { return store.MigrateDownTo(d.ctx, d.dsn, g.m.predecessor) }},
					{"Up", func() error { return store.MigrateTo(d.ctx, d.dsn, g.m.version) }},
				} {
					if err := step.do(); err != nil {
						t.Fatalf("%s after the guarded Down: %v", step.what, err)
					}
				}
				if head := appliedVersion(d.ctx, t, d.pool); head != g.m.version {
					t.Errorf("head after re-applying = %d, want %d", head, g.m.version)
				}
				if _, err := d.candidate(d.eval("draft", ""), operatorCand); err != nil {
					t.Errorf("an operator_key candidate is refused after re-applying: %v", err)
				}
				if g.m == validate && !d.modeCheckValidated() {
					t.Error("the re-applied validation left the CHECK NOT VALID")
				}
			})
		}
	}

	t.Run("state that is not organization-funded does not block", func(t *testing.T) {
		controls := []struct {
			name string
			seed func(d *evalOpDB)
		}{
			{"a legacy lead pin with no mode key", func(d *evalOpDB) { d.eval("draft", pinConfig("", "-")) }},
			{"a user_key lead pin", func(d *evalOpDB) { d.eval("draft", pinConfig("user_key", "-")) }},
			{"a user_key cross pin", func(d *evalOpDB) { d.eval("draft", pinConfig("-", "user_key")) }},
			{"a legacy cross pin with no mode key", func(d *evalOpDB) { d.eval("draft", pinConfig("-", "")) }},
			{"a null cross_binding", func(d *evalOpDB) { d.eval("draft", `{"rubric_version":1,"cross_binding":null}`) }},
			{"a NULL grade_config", func(d *evalOpDB) { d.eval("draft", "") }},
			{"a request object that names operator_key, not a pin", func(d *evalOpDB) {
				d.eval("draft", `{"rubric_version":1,"lead_reviewer":{"harness":"claude","model":"sonnet","provider_key_mode":"operator_key"}}`)
			}},
			{"a user_key candidate", func(d *evalOpDB) {
				d.mustCandidate(d.eval("draft", ""), evalCand{label: "a", provider: uuid.New(), revision: 1, mode: "user_key", custody: uuid.New(), keyRev: 0})
			}},
		}
		for _, c := range controls {
			for _, g := range guards {
				t.Run(c.name+"/"+g.name, func(t *testing.T) {
					d := versions.db(t, "evcand_ctrl_", g.m.version)
					c.seed(d)
					before := d.frozenState()
					if err := store.MigrateDownTo(d.ctx, d.dsn, g.m.predecessor); err != nil {
						t.Fatalf("the Down refused with no organization-funded state: %v", err)
					}
					if head := appliedVersion(d.ctx, t, d.pool); head != g.m.predecessor {
						t.Errorf("head after the Down = %d, want %d", head, g.m.predecessor)
					}
					if after := d.frozenState(); after != before {
						t.Errorf("the Down rewrote frozen eval state:\nbefore:\n%s\nafter:\n%s", before, after)
					}
				})
			}
		}
	})

	t.Run("operator_key stays Claude-only", func(t *testing.T) {
		d := versions.db(t, "evcand_codex_", add.version)
		def := grantsInsertOperatorDef(d.ctx, t, d.pool, "opcodex-"+uuid.NewString()[:8])
		codexOperator := evalCand{label: "a", harness: "codex", provider: def, revision: 1, mode: "operator_key", custody: uuid.New(), keyRev: 1}
		_, err := d.candidate(d.eval("draft", ""), codexOperator)
		wantViolation(t, "an operator_key Codex candidate at the widening", err, "23514", evalCandidatesModeCheck)
		// The controls: the same candidate is fine for Claude, and a Codex candidate is fine with user_key.
		claudeOperator, codexUser := codexOperator, codexOperator
		claudeOperator.harness, codexUser.mode = "claude", "user_key"
		for name, c := range map[string]evalCand{"operator_key Claude": claudeOperator, "user_key Codex": codexUser} {
			if _, err := d.candidate(d.eval("draft", ""), c); err != nil {
				t.Errorf("%s candidate refused: %v", name, err)
			}
		}
	})
}

// TestEvalCandidatesOperatorModeMigrationShapeLiveDB: the widening adds its CHECK NOT VALID and the next
// migration validates it; both heads admit both modes; each file stays inside goose's transaction with its
// short lock timeout; each Down takes the parent lock then the child lock before its guard, and the guard
// reads the two reviewer-pin locations the documented pre-rollback check reads.
func TestEvalCandidatesOperatorModeMigrationShapeLiveDB(t *testing.T) {
	add := operatorMigration(t, evalCandidatesOperatorModeMigration)
	validate := operatorMigration(t, evalCandidatesOperatorModeValidateMigration)
	if validate.predecessor != add.version {
		t.Fatalf("the validation migration %d does not directly follow %d", validate.version, add.version)
	}
	// Extracted from the documented check, so the Downs and the documentation cannot drift apart.
	pinPredicates := preRollbackReviewerPinPredicates(t)

	for _, h := range []struct {
		name      string
		m         opMigration
		validated bool
	}{
		{"the widening head", add, false},
		{"the validation head", validate, true},
	} {
		t.Run(h.name, func(t *testing.T) {
			d := newEvalOpDB(t, "evcand_shape_", h.m.version)
			if got := d.modeCheckValidated(); got != h.validated {
				t.Errorf("the mode CHECK convalidated = %t, want %t", got, h.validated)
			}
			def := uuid.New()
			for name, c := range map[string]evalCand{
				"user_key Claude":     {label: "a", provider: def, revision: 1, mode: "user_key", custody: uuid.New(), keyRev: 0},
				"operator_key Claude": {label: "a", provider: def, revision: 1, mode: "operator_key", custody: uuid.New(), keyRev: 1},
				"no provider":         {label: "a"},
			} {
				if _, err := d.candidate(d.eval("draft", ""), c); err != nil {
					t.Errorf("%s candidate refused at %s: %v", name, h.name, err)
				}
			}
			_, err := d.candidate(d.eval("draft", ""), evalCand{label: "a", provider: def, revision: 1, mode: "service_key", custody: uuid.New(), keyRev: 1})
			wantViolation(t, "an unknown mode", err, "23514", evalCandidatesModeCheck)
			codexOperator := evalCand{label: "a", harness: "codex", provider: def, revision: 1, mode: "operator_key", custody: uuid.New(), keyRev: 1}
			_, err = d.candidate(d.eval("draft", ""), codexOperator)
			wantViolation(t, "an operator_key Codex candidate", err, "23514", evalCandidatesModeCheck)
			if got := d.modeCheckDef(); !strings.Contains(got, "operator_key") || !strings.Contains(got, "user_key") || !strings.Contains(got, "claude") {
				t.Errorf("the mode CHECK = %s, want it to admit user_key, and operator_key for claude", got)
			}
		})
	}

	for _, c := range []struct {
		name string
		m    opMigration
	}{{evalCandidatesOperatorModeMigration, add}, {evalCandidatesOperatorModeValidateMigration, validate}} {
		path := fmt.Sprintf("migrations/%05d_%s.sql", c.m.version, c.name)
		raw, err := os.ReadFile(path) //nolint:gosec // G304: a path built from this package's own migrations dir and a constant name, read-only.
		if err != nil {
			t.Fatal(err)
		}
		text := string(raw)
		if strings.Contains(text, "NO TRANSACTION") {
			t.Errorf("%s opts out of the per-file transaction", path)
		}
		for _, want := range []string{"-- +goose Up\nSET LOCAL lock_timeout = '5s';", "-- +goose Down\nSET LOCAL lock_timeout = '5s';"} {
			if !strings.Contains(text, want) {
				t.Errorf("%s lacks %q", path, want)
			}
		}
		downAt := strings.Index(text, "-- +goose Down")
		if downAt < 0 {
			t.Errorf("%s has no Down", path)
			continue
		}
		down := text[downAt:]
		if !strings.Contains(down, "SET LOCAL transaction_timeout = '30s';") {
			t.Errorf("%s Down lacks SET LOCAL transaction_timeout = '30s';", path)
		}
		parent := strings.Index(down, "\nLOCK TABLE evals IN ACCESS EXCLUSIVE MODE;")
		child := strings.Index(down, "\nLOCK TABLE eval_candidates IN ACCESS EXCLUSIVE MODE;")
		guard := strings.Index(down, "DO $$")
		if parent < 0 || child < 0 || guard < 0 || parent > child || child > guard {
			t.Errorf("%s Down: LOCK evals@%d, LOCK eval_candidates@%d, first DO $$ guard@%d; want the parent lock, then the child lock, then the guard", path, parent, child, guard)
			continue
		}
		for _, pred := range pinPredicates {
			if !strings.Contains(down[guard:], pred) {
				t.Errorf("%s Down guard does not contain the documented reviewer-pin predicate %q", path, pred)
			}
		}
	}
}

// TestEvalCandidatesOperatorModeDownWaitsForWriterLiveDB: the Down locks before it checks, so a candidate
// or a reviewer pin written by a transaction still in flight is waited for and then refused, never raced.
func TestEvalCandidatesOperatorModeDownWaitsForWriterLiveDB(t *testing.T) {
	add := operatorMigration(t, evalCandidatesOperatorModeMigration)
	validate := operatorMigration(t, evalCandidatesOperatorModeValidateMigration)
	versions := newEvalOpVersions(t, add.version, validate.version)
	for _, w := range []struct {
		name  string
		write func(ctx context.Context, tx pgx.Tx, eval uuid.UUID) error
	}{
		{"a candidate writer", func(ctx context.Context, tx pgx.Tx, eval uuid.UUID) error {
			_, err := tx.Exec(ctx, `INSERT INTO eval_candidates (eval_id, label, harness, model, effort, trials, provider_id, provider_revision,
				provider_key_mode, provider_key_secret_id, provider_key_rev)
				VALUES ($1, 'a', 'claude', 'fixture-model', 'medium', 1, $2, 1, 'operator_key', $3, 1)`, eval, uuid.New(), uuid.New())
			return err
		}},
		{"a reviewer pin writer", func(ctx context.Context, tx pgx.Tx, eval uuid.UUID) error {
			_, err := tx.Exec(ctx, `UPDATE evals SET grade_config = $2::jsonb WHERE id = $1`, eval, pinConfig("operator_key", "-"))
			return err
		}},
	} {
		for _, m := range []opMigration{validate, add} {
			t.Run(fmt.Sprintf("%s at %05d", w.name, m.version), func(t *testing.T) {
				d := versions.db(t, "evcand_race_", m.version)
				eval := d.eval("draft", `{"rubric_version":1}`)
				tx, err := d.pool.Begin(d.ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = tx.Rollback(d.ctx) }()
				if err := w.write(d.ctx, tx, eval); err != nil {
					t.Fatal(err)
				}

				done := make(chan error, 1)
				go func() { done <- store.MigrateDownTo(d.ctx, d.dsn, m.predecessor) }()

				// Wait until the migration session is queued behind the writer. Its own lock_timeout (5s) starts
				// when its LOCK statement does, so a slow start here cannot expire it; commit as soon as it queues.
				blocked := false
				for deadline := time.Now().Add(20 * time.Second); !blocked && time.Now().Before(deadline); {
					select {
					case err := <-done:
						t.Fatalf("the Down finished without waiting for the in-flight writer: %v", err)
					case <-time.After(50 * time.Millisecond):
					}
					blocked = scalar[int](d.ctx, t, d.pool, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database()
						AND wait_event_type = 'Lock' AND query LIKE 'LOCK TABLE evals%'`) > 0
				}
				if !blocked {
					t.Fatal("the Down never queued on LOCK TABLE evals behind the in-flight writer")
				}
				if err := tx.Commit(d.ctx); err != nil {
					t.Fatal(err)
				}
				select {
				case err := <-done:
					wantPgError(t, "the Down after the writer committed", err, "P0001", evalOpSentinel(m))
				case <-time.After(30 * time.Second):
					t.Fatal("the Down did not finish after the writer committed")
				}
				if head := appliedVersion(d.ctx, t, d.pool); head != m.version {
					t.Errorf("head after the refused Down = %d, want %d", head, m.version)
				}
			})
		}
	}
}

// preRollbackRows runs the documented check as one statement in a read-only transaction and renders each
// row as blocker|owner|eval|run, with - for NULL.
func (d *evalOpDB) preRollbackRows(check string) []string {
	d.t.Helper()
	tx, err := d.pool.BeginTx(d.ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		d.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(d.ctx) }()
	var readOnly string
	if err := tx.QueryRow(d.ctx, `SHOW transaction_read_only`).Scan(&readOnly); err != nil || readOnly != "on" {
		d.t.Fatalf("the check's transaction is not read-only: %q, %v", readOnly, err)
	}
	rows, err := tx.Query(d.ctx, check)
	if err != nil {
		d.t.Fatalf("the documented check failed: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var (
			blocker   string
			owner     uuid.UUID
			eval, run pgtype.UUID
		)
		if err := rows.Scan(&blocker, &owner, &eval, &run); err != nil {
			d.t.Fatalf("scan a row of the documented check (want blocker, owner_user_id, eval_id, run_id): %v", err)
		}
		out = append(out, preRollbackRow(blocker, owner, eval, run))
	}
	if err := rows.Err(); err != nil {
		d.t.Fatal(err)
	}
	return out
}

func preRollbackRow(blocker string, owner uuid.UUID, eval, run pgtype.UUID) string {
	cell := func(u pgtype.UUID) string {
		if !u.Valid {
			return "-"
		}
		return uuid.UUID(u.Bytes).String()
	}
	return strings.Join([]string{blocker, owner.String(), cell(eval), cell(run)}, "|")
}

func wantPreRollbackRow(blocker string, owner uuid.UUID, eval, run uuid.UUID) string {
	cell := func(u uuid.UUID) pgtype.UUID { return pgtype.UUID{Bytes: u, Valid: u != uuid.Nil} }
	return preRollbackRow(blocker, owner, cell(eval), cell(run))
}

// TestEvalOperatorPreRollbackCheckLiveDB runs the SQL block documented in docs/providers.md. Each blocking
// case, alone in its own database, yields exactly its one row and, once cleared, none; the state that is
// not organization-funded yields none.
func TestEvalOperatorPreRollbackCheckLiveDB(t *testing.T) {
	check := preRollbackSQL(t)

	// Every status a run can still leave blocks while it carries the key; table-driven over the live set,
	// so a status added later is covered without editing this test.
	var nonTerminal []string
	for _, status := range apitypes.RunStatuses {
		if !apitypes.IsTerminalRunStatus(status) {
			nonTerminal = append(nonTerminal, status)
		}
	}
	for _, must := range []string{"queued", "claimed", "running", "paused", "limit_wait", "pool_wait", "recovery_wait"} {
		if !slices.Contains(nonTerminal, must) {
			t.Fatalf("non-terminal statuses %v lack %q", nonTerminal, must)
		}
	}

	type fixture struct {
		want  []string
		clear func()
	}
	type preRollbackCase struct {
		name    string
		arrange func(d *evalOpDB, def uuid.UUID) fixture
	}
	cases := []preRollbackCase{
		{"an operator_key candidate", func(d *evalOpDB, def uuid.UUID) fixture {
			eval := d.eval("draft", "")
			d.mustCandidate(eval, evalCand{label: "a", provider: def, revision: 1, mode: "operator_key", custody: uuid.New(), keyRev: 1})
			return fixture{[]string{wantPreRollbackRow("operator_candidate", d.owner, eval, uuid.Nil)}, func() { d.deleteEval(eval) }}
		}},
		{"two operator_key candidates of one eval", func(d *evalOpDB, def uuid.UUID) fixture {
			eval := d.eval("draft", `{"rubric_version":1}`)
			for _, label := range []string{"a", "b"} {
				d.mustCandidate(eval, evalCand{label: label, provider: def, revision: 1, mode: "operator_key", custody: uuid.New(), keyRev: 1})
			}
			return fixture{[]string{wantPreRollbackRow("operator_candidate", d.owner, eval, uuid.Nil)}, func() { d.deleteEval(eval) }}
		}},
		{"an operator lead pin", func(d *evalOpDB, def uuid.UUID) fixture {
			eval := d.eval("draft", pinConfig("operator_key", "-"))
			d.mustCandidate(eval, evalCand{label: "a"})
			return fixture{[]string{wantPreRollbackRow("operator_reviewer_pin", d.owner, eval, uuid.Nil)}, func() { d.deleteEval(eval) }}
		}},
		{"an operator cross pin with a vendor lead", func(d *evalOpDB, def uuid.UUID) fixture {
			eval := d.eval("draft", crossOnlyPinConfig())
			d.mustCandidate(eval, evalCand{label: "a"})
			return fixture{[]string{wantPreRollbackRow("operator_reviewer_pin", d.owner, eval, uuid.Nil)}, func() { d.deleteEval(eval) }}
		}},
		{"an operator lead pin and cross pin on one eval", func(d *evalOpDB, def uuid.UUID) fixture {
			eval := d.eval("draft", pinConfig("operator_key", "operator_key"))
			return fixture{[]string{wantPreRollbackRow("operator_reviewer_pin", d.owner, eval, uuid.Nil)}, func() { d.deleteEval(eval) }}
		}},
		{"a candidate and a pin on one eval", func(d *evalOpDB, def uuid.UUID) fixture {
			eval := d.eval("draft", pinConfig("-", "operator_key"))
			d.mustCandidate(eval, evalCand{label: "a", provider: def, revision: 1, mode: "operator_key", custody: uuid.New(), keyRev: 1})
			return fixture{[]string{
				wantPreRollbackRow("operator_candidate", d.owner, eval, uuid.Nil),
				wantPreRollbackRow("operator_reviewer_pin", d.owner, eval, uuid.Nil),
			}, func() { d.deleteEval(eval) }}
		}},
		{"a non-terminal operator eval_grade run", func(d *evalOpDB, def uuid.UUID) fixture {
			run := d.run("eval_grade", "running", operatorBinding(def))
			return fixture{[]string{wantPreRollbackRow("nonterminal_operator_eval_grade", d.owner, uuid.Nil, run)},
				func() { mustExec(d.ctx, d.t, d.pool, `UPDATE runs SET status = 'completed' WHERE id = $1`, run) }}
		}},
	}
	for _, status := range nonTerminal {
		cases = append(cases, preRollbackCase{"a " + status + " operator eval_trial run", func(d *evalOpDB, def uuid.UUID) fixture {
			run := d.run("eval_trial", status, operatorBinding(def))
			return fixture{[]string{wantPreRollbackRow("nonterminal_operator_eval_trial", d.owner, uuid.Nil, run)},
				func() { mustExec(d.ctx, d.t, d.pool, `UPDATE runs SET status = 'failed' WHERE id = $1`, run) }}
		}})
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := newEvalOpDB(t, "evop_prerb_", 0)
			def := newOperatorProvider(d.ctx, t, d.q, "org-"+uuid.NewString()[:8]).ID
			if rows := d.preRollbackRows(check); len(rows) != 0 {
				t.Fatalf("the check reports %v on an empty database", rows)
			}
			fx := c.arrange(d, def)
			if got := d.preRollbackRows(check); !slices.Equal(got, fx.want) {
				t.Errorf("the check reports\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(fx.want, "\n  "))
			}
			fx.clear()
			if got := d.preRollbackRows(check); len(got) != 0 {
				t.Errorf("the check still reports %v after the fixture was cleared", got)
			}
		})
	}

	t.Run("state that is not organization-funded is not reported", func(t *testing.T) {
		d := newEvalOpDB(t, "evop_prerb_ctrl_", 0)
		def := newOperatorProvider(d.ctx, t, d.q, "org-"+uuid.NewString()[:8]).ID
		perUser := evalCand{label: "a", provider: uuid.New(), revision: 1, mode: "user_key", custody: uuid.New(), keyRev: 0}
		d.mustCandidate(d.eval("draft", ""), perUser)
		d.eval("draft", pinConfig("", "-"))
		d.eval("draft", pinConfig("user_key", "user_key"))
		d.eval("draft", `{"rubric_version":1,"cross_binding":null}`)
		d.eval("draft", `{"rubric_version":1,"lead_reviewer":{"harness":"claude","model":"sonnet","provider_key_mode":"operator_key"}}`)
		for _, status := range apitypes.RunStatuses {
			if apitypes.IsTerminalRunStatus(status) {
				d.run("eval_trial", status, operatorBinding(def))
				d.run("eval_grade", status, operatorBinding(def))
			}
		}
		// An organization-funded run of another kind is outside the eval check, and a per-user eval run is
		// not organization-funded.
		d.run("task", "running", operatorBinding(def))
		d.run("task", "paused", operatorBinding(def))
		perUserRun := operatorBinding(def)
		perUserRun.mode = "user_key"
		d.run("eval_trial", "running", perUserRun)
		d.run("eval_grade", "queued", perUserRun)
		d.run("eval_trial", "running", runBinding{})
		if got := d.preRollbackRows(check); len(got) != 0 {
			t.Errorf("the check reports %v for state that is not organization-funded eval work", got)
		}
	})
}

// evalAdmission is a running eval with one candidate and its trial, ready for AdmitEvalTrial.
type evalAdmission struct {
	eval, candidate, trial uuid.UUID
	def, custody           uuid.UUID
	keyRev                 int64
}

// admissionKeyRev is the key generation every admission fixture freezes (a provider key's enablement
// revision), so a decoy or per-user key can be created at exactly the frozen value.
const admissionKeyRev = 3

// admission freezes a candidate's binding (revision 1) and creates its first trial.
func (d *evalOpDB) admission(def uuid.UUID, mode string, custody uuid.UUID, trials int) evalAdmission {
	d.t.Helper()
	a := evalAdmission{def: def, custody: custody, keyRev: admissionKeyRev}
	a.eval = d.eval("running", "")
	a.candidate = d.mustCandidate(a.eval, evalCand{label: "a", provider: def, revision: 1, mode: mode, custody: custody, keyRev: admissionKeyRev, trials: trials})
	a.trial = d.trial(a.eval, a.candidate, 1)
	return a
}

// operatorAdmission is an admissible organization-funded candidate with no user_secrets row at all.
func (d *evalOpDB) operatorAdmission() evalAdmission {
	d.t.Helper()
	def := newOperatorProvider(d.ctx, d.t, d.q, "org-"+uuid.NewString()[:8])
	return d.admission(def.ID, "operator_key", uuid.New(), 1)
}

func (d *evalOpDB) admit(owner, trial uuid.UUID) (store.EvalTrial, error) {
	return d.q.AdmitEvalTrial(d.ctx, store.AdmitEvalTrialParams{TrialID: trial, OwnerUserID: owner})
}

func (d *evalOpDB) evalTrialRuns() int {
	d.t.Helper()
	return scalar[int](d.ctx, d.t, d.pool, `SELECT count(*) FROM runs WHERE kind = 'eval_trial'`)
}

// wantNotAdmitted fails unless AdmitEvalTrial returns no row and changes nothing.
func (d *evalOpDB) wantNotAdmitted(what string, owner uuid.UUID, a evalAdmission) {
	d.t.Helper()
	if _, err := d.admit(owner, a.trial); !errors.Is(err, pgx.ErrNoRows) {
		d.t.Errorf("%s: AdmitEvalTrial = %v, want no row", what, err)
	}
	if n := d.evalTrialRuns(); n != 0 {
		d.t.Errorf("%s: %d eval_trial runs exist, want none", what, n)
	}
	if status := scalar[string](d.ctx, d.t, d.pool, `SELECT status || '/' || COALESCE(run_id::text, 'no-run') FROM eval_trials WHERE id = $1`, a.trial); status != "not_started/no-run" {
		d.t.Errorf("%s: the trial is %s, want not_started/no-run", what, status)
	}
}

// wantAdmitted admits as the eval's owner and returns the trial and its run id.
func (d *evalOpDB) wantAdmitted(what string, a evalAdmission) (store.EvalTrial, uuid.UUID) {
	d.t.Helper()
	trial, err := d.admit(d.owner, a.trial)
	if err != nil {
		d.t.Fatalf("%s: AdmitEvalTrial: %v", what, err)
	}
	if !trial.RunID.Valid || trial.Status != "running" || trial.ID != a.trial {
		d.t.Fatalf("%s: admitted trial %+v, want it linked to a run and running", what, trial)
	}
	return trial, uuid.UUID(trial.RunID.Bytes)
}

// TestAdmitEvalTrialOperatorArmLiveDB: AdmitEvalTrial dispatches on the candidate's frozen mode. A valid
// organization-funded candidate is admitted with its binding copied to the run; every way the definition,
// owner or eval can fail refuses it; and the user_secrets lookup stays out of the operator arm.
func TestAdmitEvalTrialOperatorArmLiveDB(t *testing.T) {
	t.Run("a valid operator_key candidate is admitted and its binding copied", func(t *testing.T) {
		d := newEvalOpDB(t, "evop_admit_ok_", 0)
		a := d.operatorAdmission()
		// No per-user key exists for this definition, so admission cannot be leaning on one.
		if n := scalar[int](d.ctx, t, d.pool, `SELECT count(*) FROM user_secrets WHERE provider_id = $1`, a.def); n != 0 {
			t.Fatalf("%d user_secrets rows exist for the operator definition", n)
		}
		trial, run := d.wantAdmitted("a valid operator candidate", a)
		var (
			owner, def, custody             uuid.UUID
			kind, harness, mode             string
			revision                        int32
			keyRev                          int64
			reportOnly, autoApprove, waitOn bool
		)
		err := d.pool.QueryRow(d.ctx, `SELECT user_id, kind, harness, report_only, auto_approve, wait_on_limit, model_provider_id, model_provider_revision,
			model_provider_key_mode, model_provider_key_secret_id, model_provider_key_rev FROM runs WHERE id = $1`, run).
			Scan(&owner, &kind, &harness, &reportOnly, &autoApprove, &waitOn, &def, &revision, &mode, &custody, &keyRev)
		if err != nil {
			t.Fatal(err)
		}
		if owner != d.owner || kind != "eval_trial" || harness != "claude" || !reportOnly || !autoApprove || !waitOn {
			t.Errorf("run shape: owner %s kind %q harness %q report_only %t auto_approve %t wait_on_limit %t", owner, kind, harness, reportOnly, autoApprove, waitOn)
		}
		if def != a.def || revision != 1 || mode != "operator_key" || custody != a.custody || keyRev != a.keyRev {
			t.Errorf("run binding = (%s, rev %d, %s, %s, key rev %d), want (%s, rev 1, operator_key, %s, key rev %d)",
				def, revision, mode, custody, keyRev, a.def, a.custody, a.keyRev)
		}
		if got := scalar[uuid.UUID](d.ctx, t, d.pool, `SELECT run_id FROM eval_trials WHERE id = $1`, trial.ID); got != run {
			t.Errorf("the trial links run %s, want %s", got, run)
		}
	})

	denied := []struct {
		name string
		// arrange returns the fixture and the owner id the call passes.
		arrange func(d *evalOpDB) (evalAdmission, uuid.UUID)
		// repair makes the fixture admissible, proving the refusal was for the named reason alone. Nil when
		// no repair exists; the case is then refused for as long as it exists.
		repair func(d *evalOpDB, a evalAdmission)
	}{
		{"a retired definition", func(d *evalOpDB) (evalAdmission, uuid.UUID) {
			a := d.operatorAdmission()
			d.providerKey(a.def, nilScope, a.custody, a.keyRev) // a user key must not rescue it
			mustExec(d.ctx, d.t, d.pool, `UPDATE model_providers SET retired_at = now() WHERE id = $1`, a.def)
			return a, d.owner
		}, func(d *evalOpDB, a evalAdmission) {
			mustExec(d.ctx, d.t, d.pool, `UPDATE model_providers SET retired_at = NULL WHERE id = $1`, a.def)
		}},
		{"a frozen revision with no row", func(d *evalOpDB) (evalAdmission, uuid.UUID) {
			a := d.operatorAdmission()
			mustExec(d.ctx, d.t, d.pool, `UPDATE eval_candidates SET provider_revision = 2 WHERE id = $1`, a.candidate)
			return a, d.owner
		}, func(d *evalOpDB, a evalAdmission) {
			mustExec(d.ctx, d.t, d.pool, `UPDATE eval_candidates SET provider_revision = 1 WHERE id = $1`, a.candidate)
		}},
		{"a per_user_key shared definition with an operator_key candidate and a matching per-user key", func(d *evalOpDB) (evalAdmission, uuid.UUID) {
			def := newSharedProvider(d.ctx, d.t, d.q, "shared-"+uuid.NewString()[:8])
			custody := uuid.New()
			d.providerKey(def.ID, nilScope, custody, admissionKeyRev)
			return d.admission(def.ID, "operator_key", custody, 1), d.owner
		}, func(d *evalOpDB, a evalAdmission) {
			// The same frozen identity under the per-user mode is admissible: only the mode was refused.
			mustExec(d.ctx, d.t, d.pool, `UPDATE eval_candidates SET provider_key_mode = 'user_key' WHERE id = $1`, a.candidate)
		}},
		{"an operator_key candidate on the owner's own definition with their key", func(d *evalOpDB) (evalAdmission, uuid.UUID) {
			def := newProvider(d.ctx, d.t, d.q, d.owner, "own-"+uuid.NewString()[:8])
			custody := uuid.New()
			d.providerKey(def.ID, d.owner.String(), custody, admissionKeyRev)
			return d.admission(def.ID, "operator_key", custody, 1), d.owner
		}, func(d *evalOpDB, a evalAdmission) {
			mustExec(d.ctx, d.t, d.pool, `UPDATE eval_candidates SET provider_key_mode = 'user_key' WHERE id = $1`, a.candidate)
		}},
		{"a user_key candidate on an operator definition with a matching user_secrets row", func(d *evalOpDB) (evalAdmission, uuid.UUID) {
			a := d.operatorAdmission()
			d.providerKey(a.def, nilScope, a.custody, a.keyRev)
			mustExec(d.ctx, d.t, d.pool, `UPDATE eval_candidates SET provider_key_mode = 'user_key' WHERE id = $1`, a.candidate)
			return a, d.owner
		}, nil},
		{"another owner id", func(d *evalOpDB) (evalAdmission, uuid.UUID) {
			return d.operatorAdmission(), uuid.New()
		}, nil},
		{"an eval that is not running", func(d *evalOpDB) (evalAdmission, uuid.UUID) {
			a := d.operatorAdmission()
			mustExec(d.ctx, d.t, d.pool, `UPDATE evals SET status = 'grading' WHERE id = $1`, a.eval)
			return a, d.owner
		}, func(d *evalOpDB, a evalAdmission) {
			mustExec(d.ctx, d.t, d.pool, `UPDATE evals SET status = 'running' WHERE id = $1`, a.eval)
		}},
		{"a prior trial still running", func(d *evalOpDB) (evalAdmission, uuid.UUID) {
			def := newOperatorProvider(d.ctx, d.t, d.q, "org-"+uuid.NewString()[:8])
			a := d.admission(def.ID, "operator_key", uuid.New(), 2)
			prior := a.trial
			mustExec(d.ctx, d.t, d.pool, `UPDATE eval_trials SET status = 'running' WHERE id = $1`, prior)
			a.trial = d.trial(a.eval, a.candidate, 2)
			return a, d.owner
		}, func(d *evalOpDB, a evalAdmission) {
			mustExec(d.ctx, d.t, d.pool, `UPDATE eval_trials SET status = 'completed', finished_at = now() WHERE eval_id = $1 AND ordinal = 1`, a.eval)
		}},
	}
	for _, c := range denied {
		t.Run("refuses "+c.name, func(t *testing.T) {
			d := newEvalOpDB(t, "evop_admit_no_", 0)
			a, owner := c.arrange(d)
			d.wantNotAdmitted(c.name, owner, a)
			switch {
			case c.repair != nil:
				c.repair(d, a)
				d.wantAdmitted("the repaired fixture", a)
			case owner != d.owner:
				d.wantAdmitted("the same fixture for its owner", a)
			}
		})
	}

	t.Run("requires the candidate and operator definition engines to match", func(t *testing.T) {
		d := newEvalOpDB(t, "evop_admit_codex_", 0)
		claude := newOperatorProvider(d.ctx, t, d.q, "claude-"+uuid.NewString()[:8])
		codex, err := d.q.InsertSharedOperatorModelProvider(d.ctx, store.InsertSharedOperatorModelProviderParams{
			Name: "codex-" + uuid.NewString()[:8], Engine: "codex",
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := d.q.InsertModelProviderRevision(d.ctx, store.InsertModelProviderRevisionParams{
			ProviderID: codex.ID, Revision: 1, Protocol: "openai_responses",
			BaseUrl: "https://gw.example.com/v1", AuthStyle: "bearer",
			ModelMap: []byte(`{"default":{"model":"gateway"}}`),
		}); err != nil {
			t.Fatal(err)
		}
		a := evalAdmission{eval: d.eval("running", ""), def: claude.ID, custody: uuid.New(), keyRev: admissionKeyRev}
		a.candidate = d.mustCandidate(a.eval, evalCand{label: "a", harness: "codex", provider: a.def,
			revision: 1, mode: "operator_key", custody: a.custody, keyRev: a.keyRev})
		a.trial = d.trial(a.eval, a.candidate, 1)
		d.wantNotAdmitted("a Codex candidate with a Claude operator definition", d.owner, a)
		a.def = codex.ID
		mustExec(d.ctx, t, d.pool, `UPDATE eval_candidates SET provider_id = $1 WHERE id = $2`, a.def, a.candidate)
		_, run := d.wantAdmitted("a Codex candidate with a Codex operator definition", a)
		if got := scalar[string](d.ctx, t, d.pool, `SELECT harness FROM runs WHERE id = $1`, run); got != "codex" {
			t.Errorf("admitted run harness = %q, want codex", got)
		}
	})

	t.Run("the operator arm never reaches user_secrets", func(t *testing.T) {
		d := newEvalOpDB(t, "evop_admit_plan_", 0)
		a := d.operatorAdmission()
		// A decoy: a user_secrets row whose id is the candidate's custody id, owned by the same user, for the
		// same definition, enabled, at the frozen enablement revision. The user arm would still return false
		// here (it also requires user_key mode and an owned or per_user_key definition), so this test counts
		// SubPlan loops rather than looking for a match: the lookup must not execute at all.
		d.providerKey(a.def, nilScope, a.custody, a.keyRev)
		plan := d.explainAdmission(a)
		t.Logf("AdmitEvalTrial plan for an operator_key candidate with a decoy user_secrets row:\n%s", plan.summary)
		if len(plan.userSecrets) == 0 {
			t.Fatalf("no SubPlan reads user_secrets, so the plan shape changed and this test proves nothing; plan:\n%s", plan.summary)
		}
		for _, sp := range plan.userSecrets {
			if sp.loops != 0 {
				t.Errorf("%s reads user_secrets and ran %v times for an operator_key candidate, want 0; plan:\n%s", sp.name, sp.loops, plan.summary)
			}
		}
		var operatorLoops float64
		for _, sp := range plan.operator {
			operatorLoops += sp.loops
		}
		if len(plan.operator) == 0 || operatorLoops < 1 {
			t.Errorf("the operator-arm SubPlan (model_providers, no user_secrets) ran %v times across %d subplans, want at least 1; plan:\n%s", operatorLoops, len(plan.operator), plan.summary)
		}
		if !plan.insertSeen || plan.insertRows != 1 {
			t.Errorf("the runs insert reported %v rows (seen %t), want 1: the explained statement must really admit; plan:\n%s", plan.insertRows, plan.insertSeen, plan.summary)
		}
	})

	// A refused operator candidate (retired definition) runs the operator arm, which finds nothing. An
	// unguarded OR that tries the operator arm first would then fall through to the user arm here, which the
	// admissible case above cannot show.
	t.Run("a refused operator candidate never reaches user_secrets either", func(t *testing.T) {
		d := newEvalOpDB(t, "evop_admit_plan_refused_", 0)
		a := d.operatorAdmission()
		d.providerKey(a.def, nilScope, a.custody, a.keyRev)
		mustExec(d.ctx, t, d.pool, `UPDATE model_providers SET retired_at = now() WHERE id = $1`, a.def)
		plan := d.explainAdmission(a)
		t.Logf("AdmitEvalTrial plan for a refused operator_key candidate with a decoy user_secrets row:\n%s", plan.summary)
		if len(plan.userSecrets) == 0 {
			t.Fatalf("no SubPlan reads user_secrets, so the plan shape changed and this test proves nothing; plan:\n%s", plan.summary)
		}
		for _, sp := range plan.userSecrets {
			if sp.loops != 0 {
				t.Errorf("%s reads user_secrets and ran %v times for a refused operator_key candidate, want 0; plan:\n%s", sp.name, sp.loops, plan.summary)
			}
		}
		var operatorLoops float64
		for _, sp := range plan.operator {
			operatorLoops += sp.loops
		}
		if len(plan.operator) == 0 || operatorLoops < 1 {
			t.Errorf("the operator-arm SubPlan ran %v times across %d subplans, want at least 1; plan:\n%s", operatorLoops, len(plan.operator), plan.summary)
		}
		if plan.insertSeen && plan.insertRows != 0 {
			t.Errorf("the runs insert reported %v rows for a retired definition, want 0; plan:\n%s", plan.insertRows, plan.summary)
		}
	})

	t.Run("control: a user_key candidate does reach user_secrets and never the operator arm", func(t *testing.T) {
		d := newEvalOpDB(t, "evop_admit_ctrl_", 0)
		def := newProvider(d.ctx, t, d.q, d.owner, "own-"+uuid.NewString()[:8])
		custody := uuid.New()
		d.providerKey(def.ID, d.owner.String(), custody, admissionKeyRev)
		a := d.admission(def.ID, "user_key", custody, 1)
		plan := d.explainAdmission(a)
		t.Logf("AdmitEvalTrial plan for a user_key candidate:\n%s", plan.summary)
		var userLoops, operatorLoops float64
		for _, sp := range plan.userSecrets {
			userLoops += sp.loops
		}
		for _, sp := range plan.operator {
			operatorLoops += sp.loops
		}
		if len(plan.userSecrets) == 0 || userLoops < 1 {
			t.Errorf("the user_secrets SubPlan ran %v times across %d subplans for a user_key candidate, want at least 1; plan:\n%s", userLoops, len(plan.userSecrets), plan.summary)
		}
		if operatorLoops != 0 {
			t.Errorf("the operator-arm SubPlan ran %v times for a user_key candidate, want 0; plan:\n%s", operatorLoops, plan.summary)
		}
		if !plan.insertSeen || plan.insertRows != 1 {
			t.Errorf("the runs insert reported %v rows (seen %t), want 1; plan:\n%s", plan.insertRows, plan.insertSeen, plan.summary)
		}
	})
}

// subplanFacts is one SubPlan node of an EXPLAIN (ANALYZE, FORMAT JSON) plan.
type subplanFacts struct {
	name  string
	loops float64
}

// admissionPlan is what the join-containment tests read from the plan of AdmitEvalTrial.
type admissionPlan struct {
	userSecrets []subplanFacts // SubPlans whose subtree scans user_secrets
	operator    []subplanFacts // SubPlans that scan model_providers and not user_secrets
	insertRows  float64        // Actual Rows of the Insert on runs
	insertSeen  bool
	summary     string
}

// explainAdmission runs EXPLAIN (ANALYZE) of the generated AdmitEvalTrial statement, with its real
// arguments, in a transaction that is rolled back.
func (d *evalOpDB) explainAdmission(a evalAdmission) admissionPlan {
	d.t.Helper()
	tx, err := d.pool.Begin(d.ctx)
	if err != nil {
		d.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(d.ctx) }()
	var raw []byte
	if err := tx.QueryRow(d.ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+store.AdmitEvalTrialSQL,
		a.trial, d.owner, pgtype.Text{}, pgtype.Int4{}).Scan(&raw); err != nil {
		d.t.Fatalf("EXPLAIN (ANALYZE) AdmitEvalTrial: %v", err)
	}
	var doc []map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc) != 1 {
		d.t.Fatalf("decode the plan: %v (%d entries): %s", err, len(doc), raw)
	}
	root, ok := doc[0]["Plan"].(map[string]any)
	if !ok {
		d.t.Fatalf("the plan has no root Plan: %s", raw)
	}
	var plan admissionPlan
	var summary strings.Builder
	var walk func(n map[string]any, depth int)
	walk = func(n map[string]any, depth int) {
		relations := planRelations(n)
		loops, hasLoops := n["Actual Loops"].(float64)
		if !hasLoops {
			d.t.Fatalf("a plan node lacks Actual Loops (is this EXPLAIN ANALYZE?): %v", n["Node Type"])
		}
		label := fmt.Sprint(n["Node Type"])
		if rel, ok := n["Relation Name"].(string); ok {
			label += " on " + rel
		}
		if sp, ok := n["Subplan Name"].(string); ok {
			label += " [" + fmt.Sprint(n["Parent Relationship"]) + " " + sp + "]"
		}
		fmt.Fprintf(&summary, "%s%s loops=%v rows=%v\n", strings.Repeat("  ", depth), label, loops, n["Actual Rows"])

		if n["Parent Relationship"] == "SubPlan" {
			facts := subplanFacts{name: fmt.Sprint(n["Subplan Name"]), loops: loops}
			switch {
			case slices.Contains(relations, "user_secrets"):
				plan.userSecrets = append(plan.userSecrets, facts)
			case slices.Contains(relations, "model_providers"):
				plan.operator = append(plan.operator, facts)
			}
		}
		if n["Node Type"] == "ModifyTable" && n["Operation"] == "Insert" && n["Relation Name"] == "runs" {
			plan.insertRows, _ = n["Actual Rows"].(float64)
			plan.insertSeen = true
		}
		kids, _ := n["Plans"].([]any)
		for _, k := range kids {
			if m, ok := k.(map[string]any); ok {
				walk(m, depth+1)
			}
		}
	}
	walk(root, 0)
	plan.summary = summary.String()
	return plan
}

// planRelations returns the distinct relation names scanned anywhere at or below the node.
func planRelations(n map[string]any) []string {
	var out []string
	var walk func(m map[string]any)
	walk = func(m map[string]any) {
		if rel, ok := m["Relation Name"].(string); ok && !slices.Contains(out, rel) {
			out = append(out, rel)
		}
		kids, _ := m["Plans"].([]any)
		for _, k := range kids {
			if km, ok := k.(map[string]any); ok {
				walk(km)
			}
		}
	}
	walk(n)
	return out
}

// gradeableEval is a running, confirmed eval with one completed, usage-finalized trial.
func (d *evalOpDB) gradeableEval() (eval, trial uuid.UUID) {
	d.t.Helper()
	eval = d.eval("running", "")
	cand := d.mustCandidate(eval, evalCand{label: "a"})
	trial = d.trial(eval, cand, 1)
	d.finishTrial(trial)
	return eval, trial
}

type gradeRunBinding struct {
	provider pgtype.UUID
	revision pgtype.Int4
	mode     pgtype.Text
	custody  pgtype.UUID
	keyRev   pgtype.Int8
}

func (d *evalOpDB) readGradeBinding(run uuid.UUID) gradeRunBinding {
	d.t.Helper()
	var b gradeRunBinding
	err := d.pool.QueryRow(d.ctx, `SELECT model_provider_id, model_provider_revision, model_provider_key_mode, model_provider_key_secret_id, model_provider_key_rev
		FROM runs WHERE id = $1 AND kind = 'eval_grade'`, run).Scan(&b.provider, &b.revision, &b.mode, &b.custody, &b.keyRev)
	if err != nil {
		d.t.Fatal(err)
	}
	return b
}

// TestAdmitLeadEvalGradeKeyModeLiveDB: the grade run carries the pin's frozen key mode, whichever mode it
// is, and a binding with no mode is refused by the runs binding CHECK rather than guessed.
func TestAdmitLeadEvalGradeKeyModeLiveDB(t *testing.T) {
	d := newEvalOpDB(t, "evop_grade_mode_", 0)
	own := newProvider(d.ctx, t, d.q, d.owner, "own-"+uuid.NewString()[:8])
	operator := newOperatorProvider(d.ctx, t, d.q, "org-"+uuid.NewString()[:8])
	admit := func(eval, trial uuid.UUID, def uuid.UUID, mode pgtype.Text, custody uuid.UUID, keyRev int64) (pgtype.UUID, error) {
		params := store.AdmitLeadEvalGradeParams{
			EvalID: eval, TrialID: trial, Harness: "claude",
			Model: pgtype.Text{String: "sonnet", Valid: true}, Effort: pgtype.Text{String: "medium", Valid: true},
			ProviderKeyMode: mode,
		}
		if def != uuid.Nil {
			params.ProviderID = pgtype.UUID{Bytes: def, Valid: true}
			params.ProviderRevision = pgtype.Int4{Int32: 1, Valid: true}
			params.ProviderKeySecretID = pgtype.UUID{Bytes: custody, Valid: true}
			params.ProviderKeyRev = pgtype.Int8{Int64: keyRev, Valid: true}
		}
		return d.q.AdmitLeadEvalGrade(d.ctx, params)
	}
	text := func(s string) pgtype.Text { return pgtype.Text{String: s, Valid: true} }

	for _, c := range []struct {
		name string
		def  uuid.UUID
		mode string
	}{
		{"user_key", own.ID, "user_key"},
		{"operator_key", operator.ID, "operator_key"},
	} {
		t.Run("a "+c.name+" pin lands a "+c.name+" grade run", func(t *testing.T) {
			eval, trial := d.gradeableEval()
			custodyID := uuid.New()
			run, err := admit(eval, trial, c.def, text(c.mode), custodyID, 5)
			if err != nil || !run.Valid {
				t.Fatalf("AdmitLeadEvalGrade: %v (%+v)", err, run)
			}
			b := d.readGradeBinding(uuid.UUID(run.Bytes))
			boundID := uuid.UUID(b.custody.Bytes)
			if !b.mode.Valid || b.mode.String != c.mode || uuid.UUID(b.provider.Bytes) != c.def || b.revision.Int32 != 1 {
				t.Errorf("run binding = %+v, want (%s, rev 1, %s)", b, c.def, c.mode)
			}
			if boundID != custodyID {
				t.Errorf("run binding key id = %s, want %s", boundID, custodyID)
			}
			if b.keyRev.Int64 != 5 {
				t.Errorf("run binding key rev = %d, want 5", b.keyRev.Int64)
			}
			if n := scalar[int](d.ctx, t, d.pool, `SELECT count(*) FROM eval_gradings WHERE eval_id = $1 AND run_id = $2`, eval, uuid.UUID(run.Bytes)); n != 1 {
				t.Errorf("%d eval_gradings rows link the grade run, want 1", n)
			}
		})
	}

	t.Run("a provider with no mode is refused by the binding CHECK", func(t *testing.T) {
		eval, trial := d.gradeableEval()
		runsBefore := scalar[int](d.ctx, t, d.pool, `SELECT count(*) FROM runs WHERE kind = 'eval_grade'`)
		_, err := admit(eval, trial, operator.ID, pgtype.Text{}, uuid.New(), 1)
		wantViolation(t, "a provider-bound grade with no key mode", err, "23514", "runs_model_provider_binding_check")
		if n := scalar[int](d.ctx, t, d.pool, `SELECT count(*) FROM runs WHERE kind = 'eval_grade'`); n != runsBefore {
			t.Errorf("a refused admission left %d grade runs, want %d", n, runsBefore)
		}
		if n := scalar[int](d.ctx, t, d.pool, `SELECT count(*) FROM eval_gradings WHERE eval_id = $1`, eval); n != 0 {
			t.Errorf("a refused admission left %d eval_gradings rows", n)
		}
	})

	t.Run("a mode with no provider is ignored", func(t *testing.T) {
		eval, trial := d.gradeableEval()
		run, err := admit(eval, trial, uuid.Nil, text("operator_key"), uuid.Nil, 0)
		if err != nil || !run.Valid {
			t.Fatalf("AdmitLeadEvalGrade: %v (%+v)", err, run)
		}
		if b := d.readGradeBinding(uuid.UUID(run.Bytes)); b.provider.Valid || b.mode.Valid || b.custody.Valid || b.keyRev.Valid || b.revision.Valid {
			t.Errorf("an unbound grade run carries a binding: %+v", b)
		}
	})
}

// pairwiseEval is a grading eval with two completed, usage-finalized candidates (one trial each), so a
// pairwise admission of the lead reviewer's first comparison is expected. It returns the eval and the
// first comparison's X trial.
func (d *evalOpDB) pairwiseEval() (eval, x uuid.UUID) {
	d.t.Helper()
	eval = d.eval("grading", `{"max_pairwise_runs":2,"pairwise_confirmed":true}`)
	var trials [2]uuid.UUID
	for i, label := range []string{"a", "b"} {
		cand := d.mustCandidate(eval, evalCand{label: label})
		trials[i] = d.trial(eval, cand, 1)
		d.finishTrial(trials[i])
	}
	return eval, trials[0]
}

// observed is what a session other than the admitting one can see of an eval admission.
type observed struct {
	runs, gradings, preferences int
	trialLink                   string
	prefRun, gradingRun         string
}

// observeFromAnotherSession reads the admission's rows on a pooled connection that is not the session with
// pid notPID (0: no session to avoid, as after the transaction ended).
func observeFromAnotherSession(t *testing.T, d *evalOpDB, trial uuid.UUID, notPID int32) observed {
	t.Helper()
	var o observed
	var pid int32
	err := d.pool.QueryRow(d.ctx, `SELECT pg_backend_pid(),
		(SELECT count(*) FROM runs WHERE kind IN ('eval_trial', 'eval_grade')),
		(SELECT count(*) FROM eval_gradings), (SELECT count(*) FROM eval_preferences),
		COALESCE((SELECT status || '/' || COALESCE(run_id::text, 'no-run') FROM eval_trials WHERE id = $1), 'no-trial'),
		COALESCE((SELECT string_agg(run_id::text, ',') FROM eval_preferences), '-'),
		COALESCE((SELECT string_agg(run_id::text, ',') FROM eval_gradings WHERE run_id IS NOT NULL), '-')`, trial).
		Scan(&pid, &o.runs, &o.gradings, &o.preferences, &o.trialLink, &o.prefRun, &o.gradingRun)
	if err != nil {
		t.Fatal(err)
	}
	if notPID != 0 && pid == notPID {
		t.Fatal("the observing query ran on the admitting session, so it proves nothing about visibility")
	}
	return o
}

func evalOpBackendPID(t *testing.T, d *evalOpDB, tx pgx.Tx) int32 {
	t.Helper()
	var pid int32
	if err := tx.QueryRow(d.ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	return pid
}

// TestEvalAdmissionVisibilityLiveDB: an admission is one transaction. While it is open another session
// sees none of it, a rollback leaves nothing, and a commit shows every part together.
func TestEvalAdmissionVisibilityLiveDB(t *testing.T) {
	t.Run("a trial admission", func(t *testing.T) {
		d := newEvalOpDB(t, "evop_vis_trial_", 0)
		a := d.operatorAdmission()
		attempt := func(commit bool) (trial store.EvalTrial, during observed) {
			t.Helper()
			tx, err := d.pool.Begin(d.ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(d.ctx) }()
			q := d.q.WithTx(tx)
			if _, err := q.LockEvalForOwner(d.ctx, store.LockEvalForOwnerParams{ID: a.eval, OwnerUserID: d.owner}); err != nil {
				t.Fatal(err)
			}
			trial, err = q.AdmitEvalTrial(d.ctx, store.AdmitEvalTrialParams{TrialID: a.trial, OwnerUserID: d.owner})
			if err != nil || !trial.RunID.Valid {
				t.Fatalf("AdmitEvalTrial: %v (%+v)", err, trial)
			}
			during = observeFromAnotherSession(t, d, a.trial, evalOpBackendPID(t, d, tx))
			if commit {
				err = tx.Commit(d.ctx)
			} else {
				err = tx.Rollback(d.ctx)
			}
			if err != nil {
				t.Fatal(err)
			}
			return trial, during
		}

		_, during := attempt(false)
		if during.runs != 0 || during.trialLink != "not_started/no-run" {
			t.Errorf("another session sees the open admission: %d runs, trial %s", during.runs, during.trialLink)
		}
		if after := observeFromAnotherSession(t, d, a.trial, 0); after.runs != 0 || after.trialLink != "not_started/no-run" {
			t.Errorf("after a rollback: %d runs, trial %s, want none", after.runs, after.trialLink)
		}

		trial, during := attempt(true)
		if during.runs != 0 || during.trialLink != "not_started/no-run" {
			t.Errorf("another session sees the second open admission: %d runs, trial %s", during.runs, during.trialLink)
		}
		run := uuid.UUID(trial.RunID.Bytes)
		if after := observeFromAnotherSession(t, d, a.trial, 0); after.runs != 1 || after.trialLink != "running/"+run.String() {
			t.Errorf("after the commit: %d runs, trial %s, want 1 run and running/%s", after.runs, after.trialLink, run)
		}
	})

	t.Run("a pairwise grade admission", func(t *testing.T) {
		d := newEvalOpDB(t, "evop_vis_pair_", 0)
		eval, x := d.pairwiseEval()
		attempt := func(commit bool) (run pgtype.UUID, during observed) {
			t.Helper()
			tx, err := d.pool.Begin(d.ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(d.ctx) }()
			q := d.q.WithTx(tx)
			if _, err := q.LockEvalForOwner(d.ctx, store.LockEvalForOwnerParams{ID: eval, OwnerUserID: d.owner}); err != nil {
				t.Fatal(err)
			}
			run, err = q.AdmitLeadEvalGrade(d.ctx, store.AdmitLeadEvalGradeParams{
				EvalID: eval, TrialID: x, Reviewer: pgtype.Text{String: "lead", Valid: true},
				PairOrdinal: pgtype.Int4{Int32: 1, Valid: true}, PairOrder: pgtype.Int4{Int32: 1, Valid: true},
				Harness: "claude", Model: pgtype.Text{String: "sonnet", Valid: true}, Effort: pgtype.Text{String: "medium", Valid: true},
			})
			if err != nil || !run.Valid {
				t.Fatalf("AdmitLeadEvalGrade (pairwise): %v (%+v)", err, run)
			}
			// The admitting session sees all three parts, so the other session's view is not vacuous.
			var inTx int
			if err := tx.QueryRow(d.ctx, `SELECT (SELECT count(*) FROM runs WHERE kind = 'eval_grade')
				+ (SELECT count(*) FROM eval_gradings WHERE mode = 'pairwise') + (SELECT count(*) FROM eval_preferences)`).Scan(&inTx); err != nil || inTx != 3 {
				t.Fatalf("the admitting session sees %d of the 3 rows (run, grading, preference): %v", inTx, err)
			}
			during = observeFromAnotherSession(t, d, x, evalOpBackendPID(t, d, tx))
			if commit {
				err = tx.Commit(d.ctx)
			} else {
				err = tx.Rollback(d.ctx)
			}
			if err != nil {
				t.Fatal(err)
			}
			return run, during
		}
		none := func(what string, o observed) {
			t.Helper()
			if o.runs != 0 || o.gradings != 0 || o.preferences != 0 {
				t.Errorf("%s: %d grade runs, %d eval_gradings, %d eval_preferences, want none", what, o.runs, o.gradings, o.preferences)
			}
		}

		_, during := attempt(false)
		none("another session during the open admission", during)
		none("after a rollback", observeFromAnotherSession(t, d, x, 0))

		run, during := attempt(true)
		none("another session during the second open admission", during)
		after := observeFromAnotherSession(t, d, x, 0)
		id := uuid.UUID(run.Bytes).String()
		if after.runs != 1 || after.gradings != 1 || after.preferences != 1 || after.prefRun != id || after.gradingRun != id {
			t.Errorf("after the commit: %d grade runs, %d eval_gradings (run %s), %d eval_preferences (run %s), want 1 each with run %s",
				after.runs, after.gradings, after.gradingRun, after.preferences, after.prefRun, id)
		}
	})
}
