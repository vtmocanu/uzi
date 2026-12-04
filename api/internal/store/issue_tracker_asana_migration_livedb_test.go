package store_test

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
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

// Migration Down must roll back an install that already holds an Asana connection
// with a repo linked to it: the connection delete would otherwise fail on the repo's
// foreign key (NO ACTION) and strand the schema at this version. The YouTrack connection
// and the repo linked to it are untouched (review of #4993).
func TestIssueTrackerAsanaMigrationDownWithALinkedRepoLiveDB(t *testing.T) {
	ctx, dsn := standIsolatedDB(t, "ita_down_")
	ver := issueTrackerAsanaMigrationVersion(t)
	if err := store.MigrateTo(ctx, dsn, ver); err != nil {
		t.Fatal(err)
	}
	pool, err := store.OpenPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	user, forgeConn, asana, youtrack := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	asanaRepo, youtrackRepo := uuid.New(), uuid.New()
	mustExec(ctx, t, pool, "INSERT INTO users(id,email,password_hash) VALUES($1,$2,'x')", user, user.String()+"@example.com")
	mustExec(ctx, t, pool, `INSERT INTO forge_connections(id,user_id,forge_type,base_url,bot_username,bot_forge_user_id,token_ciphertext) VALUES($1,$2,'github','https://example.com','bot',1,'x')`, forgeConn, user)
	mustExec(ctx, t, pool, `INSERT INTO issue_tracker_connections(id,user_id,kind,base_url,account_id,account_login,token_ciphertext,workspace_id) VALUES($1,$2,'asana','https://app.asana.com','1200000000000001','bot','x','1200000000000002')`, asana, user)
	mustExec(ctx, t, pool, `INSERT INTO issue_tracker_connections(id,user_id,kind,base_url,account_id,account_login,token_ciphertext) VALUES($1,$2,'youtrack','https://youtrack.example.com','1-1','bot','x')`, youtrack, user)
	for i, r := range []struct {
		id   uuid.UUID
		path string
	}{{asanaRepo, "example/asana"}, {youtrackRepo, "example/youtrack"}} {
		mustExec(ctx, t, pool, `INSERT INTO repos(id,connection_id,forge_project_id,path_with_namespace,web_url,default_branch) VALUES($1,$2,$3,$4,'https://example.com/'||$4,'main')`, r.id, forgeConn, i+1, r.path)
	}
	link := func(repo, conn uuid.UUID, project, short string) {
		mustExec(ctx, t, pool, `UPDATE repos SET issue_tracker_connection_id=$2, issue_tracker_project_id=$3, issue_tracker_project_short=$4, eligibility_tag_id='1200000000000003', eligibility_tag_name='uzi', issue_tracker_linked_at=now() WHERE id=$1`, repo, conn, project, short)
	}
	link(asanaRepo, asana, "1200000000000004", "ATLAS")
	link(youtrackRepo, youtrack, "0-1", "UZI")

	if err := store.MigrateDownTo(ctx, dsn, ver-1); err != nil {
		t.Fatalf("Down with a repo linked to an Asana connection: %v", err)
	}

	var asanaConns int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM issue_tracker_connections WHERE kind='asana'`).Scan(&asanaConns); err != nil || asanaConns != 0 {
		t.Errorf("asana connections after Down: %d err=%v", asanaConns, err)
	}
	var unlinked bool
	if err := pool.QueryRow(ctx, `SELECT issue_tracker_connection_id IS NULL AND issue_tracker_project_id IS NULL AND issue_tracker_project_short IS NULL AND eligibility_tag_id IS NULL AND eligibility_tag_name IS NULL AND issue_tracker_linked_at IS NULL FROM repos WHERE id=$1`, asanaRepo).Scan(&unlinked); err != nil || !unlinked {
		t.Errorf("the Asana repo was not unlinked as one unit: %v err=%v", unlinked, err)
	}
	var kept string
	if err := pool.QueryRow(ctx, `SELECT issue_tracker_connection_id::text FROM repos WHERE id=$1`, youtrackRepo).Scan(&kept); err != nil || kept != youtrack.String() {
		t.Errorf("the YouTrack link changed: %q err=%v", kept, err)
	}
}
