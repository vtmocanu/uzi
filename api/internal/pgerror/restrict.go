package pgerror

import (
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
)

// IsRestrictViolation recognizes a parent-side RESTRICT failure on the named
// constraint across supported PostgreSQL versions.
// PostgreSQL 18 reports 23001. Earlier versions report 23503.
func IsRestrictViolation(err error, constraint string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.ConstraintName == constraint &&
		(pgErr.Code == "23503" || pgErr.Code == "23001")
}
