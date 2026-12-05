package store_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// TestSlackNotifyPrefsLiveDB pins the Slack notification preference store (PRD #4849) against a
// REAL Postgres: the no-row default, the partial upsert that must not reset an omitted class,
// the per-class CHECK enums and the cascade on user delete. Skipped unless
// UZI_TEST_DATABASE_URL points at a throwaway Postgres.
func TestSlackNotifyPrefsLiveDB(t *testing.T) {
	dsn := os.Getenv("UZI_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("UZI_TEST_DATABASE_URL not set; run via e2e/run-store-it.sh for live-DB coverage")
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
	q := store.New(pool)

	newUser := func() uuid.UUID {
		id := uuid.New()
		mustExec(ctx, t, pool, `INSERT INTO users (id, email, password_hash) VALUES ($1, $2, 'x')`,
			id, fmt.Sprintf("slackprefs-%s@e2e", id))
		return id
	}
	txt := func(s string) pgtype.Text { return pgtype.Text{String: s, Valid: true} }
	// asDTO reads only the four class choices of a stored row: the row carries no zone, so the
	// default zone fields stand in (the quiet-hours columns have their own tests).
	asDTO := func(r store.SlackNotifyPref) apitypes.SlackNotifyPrefsDTO {
		d := apitypes.DefaultSlackNotifyPrefs()
		d.Outcome, d.Progress, d.Health, d.Automation = r.Outcome, r.Progress, r.Health, r.Automation
		return d
	}
	wantDTO := func(t *testing.T, got store.SlackNotifyPref, want apitypes.SlackNotifyPrefsDTO) {
		t.Helper()
		if g := asDTO(got); g != want {
			t.Fatalf("prefs = %+v, want %+v", g, want)
		}
	}

	t.Run("no row", func(t *testing.T) {
		u := newUser()
		if _, err := q.GetSlackNotifyPrefs(ctx, u); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("Get with no row: want pgx.ErrNoRows, got %v", err)
		}
	})

	t.Run("upsert with every class omitted yields the defaults", func(t *testing.T) {
		u := newUser()
		row, err := q.UpsertSlackNotifyPrefs(ctx, store.UpsertSlackNotifyPrefsParams{UserID: u})
		if err != nil {
			t.Fatalf("upsert: %v", err)
		}
		wantDTO(t, row, apitypes.DefaultSlackNotifyPrefs())
		got, err := q.GetSlackNotifyPrefs(ctx, u)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		wantDTO(t, got, apitypes.DefaultSlackNotifyPrefs())
	})

	t.Run("partial upserts keep the classes they omit", func(t *testing.T) {
		u := newUser()
		row, err := q.UpsertSlackNotifyPrefs(ctx, store.UpsertSlackNotifyPrefsParams{UserID: u, Progress: txt(apitypes.SlackNotifyCardOnly)})
		if err != nil {
			t.Fatalf("first upsert: %v", err)
		}
		want := apitypes.DefaultSlackNotifyPrefs()
		want.Progress = apitypes.SlackNotifyCardOnly
		wantDTO(t, row, want)

		row, err = q.UpsertSlackNotifyPrefs(ctx, store.UpsertSlackNotifyPrefsParams{UserID: u, Automation: txt(apitypes.SlackNotifyOff)})
		if err != nil {
			t.Fatalf("second upsert: %v", err)
		}
		want.Automation = apitypes.SlackNotifyOff
		wantDTO(t, row, want)

		// A conflict-path update applies each named class (not only progress and automation).
		row, err = q.UpsertSlackNotifyPrefs(ctx, store.UpsertSlackNotifyPrefsParams{UserID: u, Health: txt(apitypes.SlackNotifyCardOnly)})
		if err != nil {
			t.Fatalf("health upsert: %v", err)
		}
		want.Health = apitypes.SlackNotifyCardOnly
		wantDTO(t, row, want)

		row, err = q.UpsertSlackNotifyPrefs(ctx, store.UpsertSlackNotifyPrefsParams{UserID: u, Outcome: txt(apitypes.SlackNotifyCardOnly)})
		if err != nil {
			t.Fatalf("outcome upsert: %v", err)
		}
		want.Outcome = apitypes.SlackNotifyCardOnly
		wantDTO(t, row, want)

		// An update that names nothing is a no-op on the values.
		row, err = q.UpsertSlackNotifyPrefs(ctx, store.UpsertSlackNotifyPrefsParams{UserID: u})
		if err != nil {
			t.Fatalf("empty upsert: %v", err)
		}
		wantDTO(t, row, want)

		// A class can be set back to ping.
		row, err = q.UpsertSlackNotifyPrefs(ctx, store.UpsertSlackNotifyPrefsParams{UserID: u, Progress: txt(apitypes.SlackNotifyPing)})
		if err != nil {
			t.Fatalf("reset upsert: %v", err)
		}
		want.Progress = apitypes.SlackNotifyPing
		wantDTO(t, row, want)
	})

	// Every class's ON CONFLICT arm must keep the stored value when the class is omitted: start
	// from all four on a non-default value, then name one class at a time (re-sending its same
	// non-default value) so every class stays non-default throughout and is checked while
	// another class is the one named. A conflict arm that read EXCLUDED (the insert-side 'ping'
	// default) for any class would reset it to ping here.
	t.Run("each class survives an upsert that names only another class", func(t *testing.T) {
		u := newUser()
		row, err := q.UpsertSlackNotifyPrefs(ctx, store.UpsertSlackNotifyPrefsParams{
			UserID:     u,
			Outcome:    txt(apitypes.SlackNotifyCardOnly),
			Progress:   txt(apitypes.SlackNotifyCardOnly),
			Health:     txt(apitypes.SlackNotifyCardOnly),
			Automation: txt(apitypes.SlackNotifyOff),
		})
		if err != nil {
			t.Fatalf("seed upsert: %v", err)
		}
		want := apitypes.DefaultSlackNotifyPrefs()
		want.Outcome, want.Progress, want.Health = apitypes.SlackNotifyCardOnly, apitypes.SlackNotifyCardOnly, apitypes.SlackNotifyCardOnly
		want.Automation = apitypes.SlackNotifyOff
		wantDTO(t, row, want)

		steps := []struct {
			name   string
			params store.UpsertSlackNotifyPrefsParams
		}{
			{"outcome", store.UpsertSlackNotifyPrefsParams{UserID: u, Outcome: txt(apitypes.SlackNotifyCardOnly)}},
			{"progress", store.UpsertSlackNotifyPrefsParams{UserID: u, Progress: txt(apitypes.SlackNotifyCardOnly)}},
			{"health", store.UpsertSlackNotifyPrefsParams{UserID: u, Health: txt(apitypes.SlackNotifyCardOnly)}},
			{"automation", store.UpsertSlackNotifyPrefsParams{UserID: u, Automation: txt(apitypes.SlackNotifyOff)}},
		}
		for _, s := range steps {
			row, err = q.UpsertSlackNotifyPrefs(ctx, s.params)
			if err != nil {
				t.Fatalf("upsert %s only: %v", s.name, err)
			}
			wantDTO(t, row, want) // nothing moves: the named class is re-sent unchanged, the rest are kept
		}
	})

	t.Run("CHECK constraints", func(t *testing.T) {
		u := newUser()
		checkViolation := func(t *testing.T, what string, err error) {
			t.Helper()
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
				t.Fatalf("%s: want SQLSTATE 23514, got %v", what, err)
			}
		}
		_, err := q.UpsertSlackNotifyPrefs(ctx, store.UpsertSlackNotifyPrefsParams{UserID: u, Outcome: txt(apitypes.SlackNotifyOff)})
		checkViolation(t, "outcome=off", err)
		_, err = q.UpsertSlackNotifyPrefs(ctx, store.UpsertSlackNotifyPrefsParams{UserID: u, Progress: txt(apitypes.SlackNotifyDigestOnly)})
		checkViolation(t, "progress=digest_only", err)
		_, err = q.UpsertSlackNotifyPrefs(ctx, store.UpsertSlackNotifyPrefsParams{UserID: u, Health: txt(apitypes.SlackNotifyOff)})
		checkViolation(t, "health=off", err)
		_, err = q.UpsertSlackNotifyPrefs(ctx, store.UpsertSlackNotifyPrefsParams{UserID: u, Automation: txt(apitypes.SlackNotifyCardOnly)})
		checkViolation(t, "automation=card_only", err)

		// The same checks hold on the conflict path, where the row already exists.
		if _, err := q.UpsertSlackNotifyPrefs(ctx, store.UpsertSlackNotifyPrefsParams{UserID: u}); err != nil {
			t.Fatalf("seed row: %v", err)
		}
		_, err = q.UpsertSlackNotifyPrefs(ctx, store.UpsertSlackNotifyPrefsParams{UserID: u, Outcome: txt(apitypes.SlackNotifyOff)})
		checkViolation(t, "update outcome=off", err)

		// automation = digest_only needs a digest time (the M2 table CHECK): alone it is refused,
		// beside a digest time in the same call it is admitted.
		_, err = q.UpsertSlackNotifyPrefs(ctx, store.UpsertSlackNotifyPrefsParams{UserID: u, Automation: txt(apitypes.SlackNotifyDigestOnly)})
		checkViolation(t, "automation=digest_only without a digest time", err)
		row, err := q.UpsertSlackNotifyPrefs(ctx, store.UpsertSlackNotifyPrefsParams{
			UserID: u, Automation: txt(apitypes.SlackNotifyDigestOnly), SetDigest: true,
			DigestAt: pgtype.Time{Microseconds: (8*3600 + 30*60) * 1_000_000, Valid: true},
		})
		if err != nil {
			t.Fatalf("automation=digest_only beside a digest time must be admitted: %v", err)
		}
		if row.Automation != apitypes.SlackNotifyDigestOnly || !row.DigestAt.Valid {
			t.Fatalf("automation/digest_at = %q/%v, want digest_only with a digest time", row.Automation, row.DigestAt)
		}
	})

	t.Run("show_run_details", func(t *testing.T) {
		u := newUser()
		if _, err := q.GetSlackShowRunDetails(ctx, u); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("GetSlackShowRunDetails with no row: want pgx.ErrNoRows, got %v", err)
		}
		ctxRow, err := q.GetSlackNotifyContext(ctx, u)
		if err != nil || ctxRow.ShowRunDetails {
			t.Fatalf("context with no prefs row = %+v, %v; want show_run_details false", ctxRow, err)
		}
		on := pgtype.Bool{Bool: true, Valid: true}
		row, err := q.UpsertSlackNotifyPrefs(ctx, store.UpsertSlackNotifyPrefsParams{UserID: u, ShowRunDetails: on})
		if err != nil || !row.ShowRunDetails {
			t.Fatalf("upsert true = %+v, %v; want persisted true", row, err)
		}
		row, err = q.UpsertSlackNotifyPrefs(ctx, store.UpsertSlackNotifyPrefsParams{UserID: u, Progress: txt(apitypes.SlackNotifyCardOnly)})
		if err != nil || !row.ShowRunDetails {
			t.Fatalf("upsert of another field = %+v, %v; want show_run_details kept true", row, err)
		}
		if got, err := q.GetSlackShowRunDetails(ctx, u); err != nil || !got {
			t.Fatalf("GetSlackShowRunDetails = %v, %v; want true", got, err)
		}
		if ctxRow, err = q.GetSlackNotifyContext(ctx, u); err != nil || !ctxRow.ShowRunDetails {
			t.Fatalf("context = %+v, %v; want show_run_details true", ctxRow, err)
		}
		row, err = q.UpsertSlackNotifyPrefs(ctx, store.UpsertSlackNotifyPrefsParams{UserID: u, ShowRunDetails: pgtype.Bool{Bool: false, Valid: true}})
		if err != nil || row.ShowRunDetails {
			t.Fatalf("upsert false = %+v, %v; want persisted false", row, err)
		}
		if got, err := q.GetSlackShowRunDetails(ctx, u); err != nil || got {
			t.Fatalf("GetSlackShowRunDetails after false = %v, %v; want false", got, err)
		}
		// A first save that names only another field leaves the default.
		u2 := newUser()
		if row, err = q.UpsertSlackNotifyPrefs(ctx, store.UpsertSlackNotifyPrefsParams{UserID: u2, Health: txt(apitypes.SlackNotifyCardOnly)}); err != nil || row.ShowRunDetails {
			t.Fatalf("first upsert without the field = %+v, %v; want false", row, err)
		}
	})

	t.Run("deleting the user cascades the row", func(t *testing.T) {
		u := newUser()
		if _, err := q.UpsertSlackNotifyPrefs(ctx, store.UpsertSlackNotifyPrefsParams{UserID: u, Health: txt(apitypes.SlackNotifyCardOnly)}); err != nil {
			t.Fatalf("upsert: %v", err)
		}
		mustExec(ctx, t, pool, `DELETE FROM users WHERE id = $1`, u)
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM slack_notify_prefs WHERE user_id = $1`, u).Scan(&n); err != nil {
			t.Fatalf("count: %v", err)
		}
		if n != 0 {
			t.Fatalf("%d prefs rows survived the user's deletion", n)
		}
	})
}
