package store_test

import (
	"context"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// issueTrackerAsanaMigrationVersion parses the version prefix of the migration whose file
// name ends _issue_tracker_asana.sql, so a merge-time renumber is followed automatically.
func issueTrackerAsanaMigrationVersion(t *testing.T) int64 {
	t.Helper()
	matches, err := filepath.Glob("migrations/*_issue_tracker_asana.sql")
	if err != nil || len(matches) != 1 {
		t.Fatalf("asana migration files=%v err=%v", matches, err)
	}
	prefix, _, ok := strings.Cut(filepath.Base(matches[0]), "_")
	v, err := strconv.ParseInt(prefix, 10, 64)
	if !ok || err != nil {
		t.Fatalf("migration prefix %q: %v", prefix, err)
	}
	return v
}

// asanaDownFixture migrates an isolated database to the Asana migration and seeds a user, a
// forge connection, a YouTrack connection with a repo linked to it, and (when withAsana) an
// Asana connection with a linked repo and one task number.
func asanaDownFixture(t *testing.T, prefix string, withAsana bool) (context.Context, string, *pgxpool.Pool, int64) {
	t.Helper()
	ctx, dsn := standIsolatedDB(t, prefix)
	ver := issueTrackerAsanaMigrationVersion(t)
	if err := store.MigrateTo(ctx, dsn, ver); err != nil {
		t.Fatal(err)
	}
	pool, err := store.OpenPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	user, forgeConn, youtrack := uuid.New(), uuid.New(), uuid.New()
	mustExec(ctx, t, pool, "INSERT INTO users(id,email,password_hash) VALUES($1,$2,'x')", user, user.String()+"@example.com")
	mustExec(ctx, t, pool, `INSERT INTO forge_connections(id,user_id,forge_type,base_url,bot_username,bot_forge_user_id,token_ciphertext) VALUES($1,$2,'github','https://example.com','bot',1,'x')`, forgeConn, user)
	mustExec(ctx, t, pool, `INSERT INTO issue_tracker_connections(id,user_id,kind,base_url,account_id,account_login,token_ciphertext) VALUES($1,$2,'youtrack','https://youtrack.example.com','1-1','bot','x')`, youtrack, user)
	addLinkedRepo := func(n int, conn uuid.UUID, project, short string) {
		repo := uuid.New()
		mustExec(ctx, t, pool, `INSERT INTO repos(id,connection_id,forge_project_id,path_with_namespace,web_url,default_branch) VALUES($1,$2,$3,$4,'https://example.com/'||$4,'main')`, repo, forgeConn, n, "example/r"+strconv.Itoa(n))
		mustExec(ctx, t, pool, `UPDATE repos SET issue_tracker_connection_id=$2, issue_tracker_project_id=$3, issue_tracker_project_short=$4, eligibility_tag_id='14', eligibility_tag_name='uzi', issue_tracker_linked_at=now() WHERE id=$1`, repo, conn, project, short)
	}
	addLinkedRepo(1, youtrack, "0-1", "UZI")
	if withAsana {
		asana := uuid.New()
		mustExec(ctx, t, pool, `INSERT INTO issue_tracker_connections(id,user_id,kind,base_url,account_id,account_login,token_ciphertext,workspace_id) VALUES($1,$2,'asana','https://app.asana.com','11','bot','x','12')`, asana, user)
		addLinkedRepo(2, asana, "13", "ATLAS")
		mustExec(ctx, t, pool, `INSERT INTO issue_tracker_task_refs(connection_id,project_id,iid,external_id) VALUES($1,'13',1,'15')`, asana)
	}
	return ctx, dsn, pool, ver
}

// The Asana migration's Down refuses while any Asana data exists, and leaves the schema and
// the data as they were: rolling back would let a linked repo resolve its issue numbers
// through the forge, where the same number can name a different issue (review of #4993).
func TestIssueTrackerAsanaMigrationDownRefusesWithAsanaDataLiveDB(t *testing.T) {
	ctx, dsn, pool, ver := asanaDownFixture(t, "ita_down_refuse_", true)
	err := store.MigrateDownTo(ctx, dsn, ver-1)
	if err == nil || !strings.Contains(err.Error(), "Down refused") {
		t.Fatalf("Down with Asana data: err=%v, want the refusal", err)
	}
	var applied bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM goose_db_version WHERE version_id=$1 AND is_applied)`, ver).Scan(&applied); err != nil || !applied {
		t.Errorf("the migration is no longer applied after a refused Down: %v err=%v", applied, err)
	}
	var conns, refs, links int
	if err := pool.QueryRow(ctx, `SELECT
	    (SELECT count(*) FROM issue_tracker_connections WHERE kind='asana'),
	    (SELECT count(*) FROM issue_tracker_task_refs),
	    (SELECT count(*) FROM repos WHERE issue_tracker_connection_id IS NOT NULL)`).Scan(&conns, &refs, &links); err != nil {
		t.Fatal(err)
	}
	if conns != 1 || refs != 1 || links != 2 {
		t.Errorf("after a refused Down: asana connections=%d task refs=%d linked repos=%d, want 1, 1 and 2", conns, refs, links)
	}
}

// Without Asana data the Down runs, and the YouTrack connection and its link stay.
func TestIssueTrackerAsanaMigrationDownWithoutAsanaDataLiveDB(t *testing.T) {
	ctx, dsn, pool, ver := asanaDownFixture(t, "ita_down_clean_", false)
	if err := store.MigrateDownTo(ctx, dsn, ver-1); err != nil {
		t.Fatalf("Down without Asana data: %v", err)
	}
	var refsTable bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('issue_tracker_task_refs') IS NOT NULL`).Scan(&refsTable); err != nil || refsTable {
		t.Errorf("issue_tracker_task_refs still exists after Down: %v err=%v", refsTable, err)
	}
	var links int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM repos r JOIN issue_tracker_connections c ON c.id = r.issue_tracker_connection_id WHERE c.kind='youtrack'`).Scan(&links); err != nil || links != 1 {
		t.Errorf("the YouTrack link after Down: %d err=%v", links, err)
	}
}
