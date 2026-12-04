package issuetrackersvc

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/vtmocanu/uzi/api/internal/issuetracker"
	"github.com/vtmocanu/uzi/api/internal/store"
)

const (
	// sqlStateUniqueViolation is a duplicate on a unique key: here, another allocation took
	// the number this one computed.
	sqlStateUniqueViolation = "23505"
	// taskRefBatch bounds the gids of one lookup statement.
	taskRefBatch = 500
	// taskRefAttempts bounds the retries of one allocation. Each lost round means another
	// allocation committed, so the bound is the number of allocators contending at once.
	taskRefAttempts = 100
)

// taskRefQueries is the slice of *store.Queries the task numbers use. It is a separate
// interface, found on the Service's Querier by assertion, so it is not part of Querier.
type taskRefQueries interface {
	LookupIssueTrackerTaskRefs(ctx context.Context, arg store.LookupIssueTrackerTaskRefsParams) ([]store.LookupIssueTrackerTaskRefsRow, error)
	InsertIssueTrackerTaskRef(ctx context.Context, arg store.InsertIssueTrackerTaskRefParams) (int64, error)
	GetIssueTrackerTaskRefExternalID(ctx context.Context, arg store.GetIssueTrackerTaskRefExternalIDParams) (string, error)
}

var _ taskRefQueries = (*store.Queries)(nil)

// storeTaskRefs is issuetracker.TaskRefs over the issue_tracker_task_refs table, scoped to
// one connection and one tracker project (PRD #4765 A1). It stores no repo issue number, so
// two repos linked to one project agree on a task's number. Every statement runs on its
// own, outside any transaction: an allocation either commits or loses to a concurrent one
// and is retried.
type storeTaskRefs struct {
	q       taskRefQueries
	connID  uuid.UUID
	project string
}

var _ issuetracker.TaskRefs = (*storeTaskRefs)(nil)

func (r *storeTaskRefs) Lookup(ctx context.Context, ids []string) (map[string]int64, error) {
	out := make(map[string]int64, len(ids))
	uniq := dedupe(ids)
	for start := 0; start < len(uniq); start += taskRefBatch {
		rows, err := r.q.LookupIssueTrackerTaskRefs(ctx, store.LookupIssueTrackerTaskRefsParams{
			ConnectionID: r.connID, ProjectID: r.project, ExternalIds: uniq[start:min(start+taskRefBatch, len(uniq))],
		})
		if err != nil {
			return nil, fmt.Errorf("look up task numbers: %w", err)
		}
		for _, row := range rows {
			out[row.ExternalID] = row.Iid
		}
	}
	return out, nil
}

func (r *storeTaskRefs) Numbers(ctx context.Context, ids []string) (map[string]int64, error) {
	out, err := r.Lookup(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, id := range dedupe(ids) {
		if _, ok := out[id]; ok {
			continue
		}
		n, err := r.allocate(ctx, id)
		if err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, nil
}

// allocate gives id the next number of the project, or returns the one it already has.
func (r *storeTaskRefs) allocate(ctx context.Context, id string) (int64, error) {
	for range taskRefAttempts {
		n, err := r.q.InsertIssueTrackerTaskRef(ctx, store.InsertIssueTrackerTaskRefParams{ConnectionID: r.connID, ProjectID: r.project, ExternalID: id})
		if err == nil {
			return n, nil
		}
		var pe *pgconn.PgError
		if !errors.Is(err, pgx.ErrNoRows) && (!errors.As(err, &pe) || pe.Code != sqlStateUniqueViolation) {
			return 0, fmt.Errorf("allocate a task number: %w", err)
		}
		// No row: the id has a number already. A unique violation: another allocation took
		// the number computed here, and may have been this very id. Either way the id may
		// be numbered now; if not, the retry computes a fresh maximum.
		known, err := r.Lookup(ctx, []string{id})
		if err != nil {
			return 0, err
		}
		if n, ok := known[id]; ok {
			return n, nil
		}
	}
	return 0, errors.New("allocate a task number: too many concurrent allocations")
}

func (r *storeTaskRefs) External(ctx context.Context, number int64) (string, error) {
	if number < 1 {
		return "", issuetracker.ErrTaskRefNotFound
	}
	id, err := r.q.GetIssueTrackerTaskRefExternalID(ctx, store.GetIssueTrackerTaskRefExternalIDParams{ConnectionID: r.connID, ProjectID: r.project, Iid: number})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", issuetracker.ErrTaskRefNotFound
	}
	if err != nil {
		return "", fmt.Errorf("resolve a task number: %w", err)
	}
	return id, nil
}

// dedupe returns ids without repeats, in first-seen order.
func dedupe(ids []string) []string {
	seen := make(map[string]bool, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}
