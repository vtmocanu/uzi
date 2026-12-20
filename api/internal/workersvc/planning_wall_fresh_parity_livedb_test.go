package workersvc

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #5207: fn_planning_wall_fresh_claim (the SQL predicate ClaimRun, the fleet-spread peer and the fresh
// resume locked step evaluate) must equal planningWallFreshClaim (the Go predicate claim assembly uses to set
// planning_wall_fresh), or a worker could be offered a fresh-context claim the gate never saw. Every run kind
// crosses the NULL / non-NULL matrix of the four marker and proof columns, including the equal and the
// less-than-or-equal proof generations. Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres.
func TestPlanningWallFreshClaimParityLiveDB(t *testing.T) {
	dsn := os.Getenv("UZI_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("UZI_TEST_DATABASE_URL not set; run via ./e2e/run-store-it.sh for live-DB coverage")
	}
	ctx := context.Background()
	if err := store.Migrate(ctx, dsn); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	pool, err := store.OpenPool(ctx, dsn)
	if err != nil {
		t.Fatalf("open pool: %v", err)
	}
	defer pool.Close()

	kinds := append(runkind.All(), "a_kind_added_after_this_test")
	i8 := func(n int64) pgtype.Int8 { return pgtype.Int8{Int64: n, Valid: true} }
	tx := func(s string) pgtype.Text { return pgtype.Text{String: s, Valid: true} }
	wallGenerations := []pgtype.Int8{{}, i8(3)}
	sessions := []pgtype.Text{{}, tx("s1")}
	proofIDs := []pgtype.Text{{}, tx("s1"), tx("s2")}
	// The proof generation below, at and above the marker (3), and NULL.
	proofGenerations := []pgtype.Int8{{}, i8(2), i8(3), i8(4)}

	excluded := map[string]bool{runkind.Chat: true, runkind.Judge: true, runkind.Job: true, runkind.EvalGrade: true}
	var rows, fresh int
	for _, kind := range kinds {
		for _, wall := range wallGenerations {
			for _, session := range sessions {
				for _, proofID := range proofIDs {
					for _, proofGen := range proofGenerations {
						run := store.Run{
							Kind: kind, PlanningWallGeneration: wall, SessionID: session,
							PlanningWallSessionProofID: proofID, PlanningWallSessionProofGeneration: proofGen,
						}
						var sqlResult pgtype.Bool
						if err := pool.QueryRow(ctx, `SELECT fn_planning_wall_fresh_claim($1::text, $2::bigint, $3::text, $4::text, $5::bigint)`,
							run.Kind, run.PlanningWallGeneration, run.SessionID, run.PlanningWallSessionProofID, run.PlanningWallSessionProofGeneration).
							Scan(&sqlResult); err != nil {
							t.Fatalf("kind=%q wall=%v session=%v proof=(%v,%v): %v", kind, wall, session, proofID, proofGen, err)
						}
						if !sqlResult.Valid {
							t.Fatalf("kind=%q wall=%v session=%v proof=(%v,%v): the SQL predicate returned NULL, want a definite boolean",
								kind, wall, session, proofID, proofGen)
						}
						want := planningWallFreshClaim(run)
						if sqlResult.Bool != want {
							t.Fatalf("kind=%q wall=%v session=%v proof=(%v,%v): SQL = %t, Go = %t",
								kind, wall, session, proofID, proofGen, sqlResult.Bool, want)
						}
						// Pinned independently of the two implementations: an unproven marker (no session, no proof)
						// is a fresh-context claim on every kind whose claim reaches the planning assembly, and on none of
						// the four kinds whose payload is built elsewhere.
						if wall.Valid && !session.Valid && !proofID.Valid && !proofGen.Valid && want == excluded[kind] {
							t.Fatalf("kind=%q with an unproven marker: fresh-context claim = %t, want %t", kind, want, !excluded[kind])
						}
						rows++
						if want {
							fresh++
						}
					}
				}
			}
		}
	}
	// The matrix reaches both answers: a vacuous run (nothing marked, or every row marked) would hide a
	// predicate that ignored its inputs.
	if rows == 0 || fresh == 0 || fresh == rows {
		t.Fatalf("matrix is degenerate: %d of %d rows are fresh-context claims", fresh, rows)
	}
}
