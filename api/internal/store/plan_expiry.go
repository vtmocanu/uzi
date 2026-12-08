package store

import (
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
)

// planExpiredSQLState is the SQLSTATE run_user_inputs_plan_expired_trg (migration 00606) raises when
// a plan verdict or a deliberate-stop input is inserted for a run whose plan approval already
// expired. Class UZ is not a PostgreSQL class; UZ417 follows UZ416 (fresh resume).
const planExpiredSQLState = "UZ417"

// IsPlanExpired reports whether err is the plan-expiry guard's refusal: a verdict writer lost the
// race to the plan_approval_expired terminal. Handlers answer it with 409 plan_expired.
func IsPlanExpired(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == planExpiredSQLState
}
