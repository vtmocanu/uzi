package uzicli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
)

// client_repos.go holds the repo, worker and project-sync verbs (uzi repo /
// uzi worker / uzi project-sync) of the Client/HTTPClient split out of client.go (PRD #1017).

// WorkerCustodyConflictError is the DISTINGUISHABLE typed error DeleteWorker returns
// when the server refuses the delete with a 409 because the worker still retains
// unpublished committed work for durable recovery (PRD #1296 M4b, D3) — as opposed to
// the active-runs 409 (see WorkerActiveRunsConflictError). It carries the open-hold
// count and the server's message so `uzi worker rm` can print the recover-or-discard
// guidance instead of a bare "conflict".
//
// It wraps the *ExitError (ExitConflict) via Unwrap so ExitCodeFor still resolves exit 5
// for a caller that returns it straight to main, while errors.As reaches BOTH this type
// (to read Holds) and the underlying *ExitError.
//
// BlockingHolds is the server's CAPPED listing of the holds that block the delete (always
// non-nil, possibly empty); BlockingHoldsTotal is the authoritative count and can exceed
// len(BlockingHolds). An older server omits the listing: BlockingHolds is then empty and
// BlockingHoldsTotal falls back to Holds.
type WorkerCustodyConflictError struct {
	// Holds is the number of open custody holds the delete would have destroyed.
	Holds int64
	// BlockingHolds names the blocking holds (capped by the server; never nil).
	BlockingHolds []WorkerBlockingHold
	// BlockingHoldsTotal is the real number of blocking holds.
	BlockingHoldsTotal int64
	// Err is the shared 409 → ExitConflict error, whose message is the server's
	// {"error": "..."} body verbatim.
	Err *ExitError
}

func (e *WorkerCustodyConflictError) Error() string { return e.Err.Error() }
func (e *WorkerCustodyConflictError) Unwrap() error { return e.Err }

// WorkerBlockingHold is one open custody hold blocking a worker delete, as the server
// names it in the custody 409. HoldID and RunID are the full ids that
// `uzi run discard <run-id> --hold <hold-id>` needs; Title may be empty.
type WorkerBlockingHold struct {
	HoldID     string `json:"hold_id"`
	RunID      string `json:"run_id"`
	Generation int64  `json:"generation"`
	Kind       string `json:"kind"`
	Title      string `json:"title"`
}

// WorkerActiveRun is one run blocking a worker delete, as the server names it in the
// active-runs 409 (#3390). IssueIID is nil for runs without an issue (chats).
type WorkerActiveRun struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	Status   string `json:"status"`
	IssueIID *int64 `json:"issue_iid"`
	Title    string `json:"title"`
}

// WorkerActiveRunsConflictError is the typed error DeleteWorker returns for the
// active-runs 409 when the server names the blocking runs (#3390). Runs is the server's
// capped listing (non-nil, possibly empty); Total is the real count, which can exceed
// len(Runs). Like WorkerCustodyConflictError it wraps the *ExitError (ExitConflict).
type WorkerActiveRunsConflictError struct {
	Runs  []WorkerActiveRun
	Total int64
	Err   *ExitError
}

func (e *WorkerActiveRunsConflictError) Error() string { return e.Err.Error() }
func (e *WorkerActiveRunsConflictError) Unwrap() error { return e.Err }

func (c *HTTPClient) ListWorkers(ctx context.Context) ([]apitypes.WorkerDTO, error) {
	var env struct {
		Workers []apitypes.WorkerDTO `json:"workers"`
	}
	if err := c.get(ctx, "/api/workers", &env); err != nil {
		return nil, err
	}
	return env.Workers, nil
}

func (c *HTTPClient) CordonWorker(ctx context.Context, id, reason string) (apitypes.WorkerDTO, error) {
	path := "/api/workers/" + url.PathEscape(id) + "/cordon"
	resp, body, err := c.doJSONRead(ctx, http.MethodPost, path, struct {
		Reason string `json:"reason,omitempty"`
	}{reason})
	if err != nil {
		return apitypes.WorkerDTO{}, err
	}
	return decodeManualWorkerResponse(resp, body, path)
}

func (c *HTTPClient) UncordonWorker(ctx context.Context, id string) (apitypes.WorkerDTO, error) {
	path := "/api/workers/" + url.PathEscape(id) + "/cordon"
	resp, body, err := c.doJSONRead(ctx, http.MethodDelete, path, nil)
	if err != nil {
		return apitypes.WorkerDTO{}, err
	}
	return decodeManualWorkerResponse(resp, body, path)
}

func decodeManualWorkerResponse(resp *http.Response, body []byte, path string) (apitypes.WorkerDTO, error) {
	var out struct {
		Worker *apitypes.WorkerDTO `json:"worker"`
	}
	if err := decode2xx(resp, body, path, &out); err != nil {
		return apitypes.WorkerDTO{}, err
	}
	if out.Worker == nil || out.Worker.ID == "" {
		return apitypes.WorkerDTO{}, Exitf(ExitGeneric, "worker cordon response is missing the updated worker")
	}
	return *out.Worker, nil
}

func (c *HTTPClient) DeleteWorker(ctx context.Context, id string) error {
	path := "/api/workers/" + url.PathEscape(id)
	resp, body, err := c.doJSONRead(ctx, http.MethodDelete, path, nil)
	if err != nil {
		return err
	}
	// A 409 carrying a `custody_holds` count is the recovery-custody refusal (PRD #1296
	// M4b): the worker still retains unpublished committed work whose only durable copy
	// this delete would destroy. Surface it as a DISTINGUISHABLE typed error so
	// `uzi worker rm` can print the recover-or-discard guidance. A 409 carrying an
	// `active_runs` key names the blocking runs (#3390); a 409 with neither key (an older
	// server) falls through to the shared statusError → ExitConflict path unchanged.
	if resp.StatusCode == http.StatusConflict {
		if holds, ok := custodyHoldsFromBody(body); ok {
			list, total := blockingHoldsFromBody(body, holds)
			return &WorkerCustodyConflictError{
				Holds:              holds,
				BlockingHolds:      list,
				BlockingHoldsTotal: total,
				Err:                statusError(resp.StatusCode, body, resp.Header.Get("Retry-After")),
			}
		}
		if runs, total, ok := activeRunsFromBody(body); ok {
			return &WorkerActiveRunsConflictError{
				Runs:  runs,
				Total: total,
				Err:   statusError(resp.StatusCode, body, resp.Header.Get("Retry-After")),
			}
		}
	}
	return decode2xx(resp, body, path, nil)
}

// custodyHoldsFromBody reads the `custody_holds` count from a delete-refusal body and
// reports whether the field was present. Its presence is what distinguishes the
// recovery-custody 409 (PRD #1296 M4b) from the ordinary active-runs 409, which omits
// it; a pointer target keeps an explicit zero-count field distinct from an absent one.
func custodyHoldsFromBody(body []byte) (int64, bool) {
	var b struct {
		CustodyHolds *int64 `json:"custody_holds"`
	}
	if json.Unmarshal(body, &b) != nil || b.CustodyHolds == nil {
		return 0, false
	}
	return *b.CustodyHolds, true
}

// blockingHoldsFromBody reads the `blocking_holds` listing and `blocking_holds_total`
// from a custody-refusal body. The list is always non-nil; the total falls back to the
// custody_holds count when the server omits it (an older server, or a list without a total).
func blockingHoldsFromBody(body []byte, holds int64) ([]WorkerBlockingHold, int64) {
	var b struct {
		BlockingHolds []WorkerBlockingHold `json:"blocking_holds"`
		Total         *int64               `json:"blocking_holds_total"`
	}
	if json.Unmarshal(body, &b) != nil {
		return []WorkerBlockingHold{}, holds
	}
	list := b.BlockingHolds
	if list == nil {
		list = []WorkerBlockingHold{}
	}
	if b.Total == nil {
		return list, holds
	}
	return list, *b.Total
}

// activeRunsFromBody reads the `active_runs` listing and `active_runs_total` from a
// delete-refusal body and reports whether the listing key was present. Presence is keyed
// through a pointer to the slice so an explicit empty array still counts as present; Runs
// is returned non-nil.
func activeRunsFromBody(body []byte) ([]WorkerActiveRun, int64, bool) {
	var b struct {
		ActiveRuns *[]WorkerActiveRun `json:"active_runs"`
		Total      int64              `json:"active_runs_total"`
	}
	if json.Unmarshal(body, &b) != nil || b.ActiveRuns == nil {
		return nil, 0, false
	}
	runs := *b.ActiveRuns
	if runs == nil {
		runs = []WorkerActiveRun{}
	}
	return runs, b.Total, true
}

func (c *HTTPClient) DeleteRepo(ctx context.Context, id string) error {
	return c.del(ctx, "/api/repos/"+url.PathEscape(id))
}

func (c *HTTPClient) SetWorkerBindMode(ctx context.Context, id, mode, label string) (apitypes.WorkerDTO, error) {
	// An empty label sends JSON null, which is what a non-pinned mode requires —
	// distinct from omitting the field, which would mean "leave it alone". *string is
	// what makes the two expressible on the wire, and the server REFUSES a label
	// alongside default/auto rather than quietly dropping one of them.
	body := struct {
		AnthropicBindMode string  `json:"anthropic_bind_mode"`
		AnthropicToken    *string `json:"anthropic_token"`
	}{AnthropicBindMode: mode}
	if label != "" {
		body.AnthropicToken = &label
	}
	var env struct {
		Worker apitypes.WorkerDTO `json:"worker"`
	}
	if err := c.patch(ctx, "/api/workers/"+url.PathEscape(id), body, &env); err != nil {
		return apitypes.WorkerDTO{}, err
	}
	return env.Worker, nil
}

func (c *HTTPClient) ListRepos(ctx context.Context) ([]apitypes.RepoDTO, error) {
	var env struct {
		Repos []apitypes.RepoDTO `json:"repos"`
	}
	if err := c.get(ctx, "/api/repos", &env); err != nil {
		return nil, err
	}
	return env.Repos, nil
}

func (c *HTTPClient) ListRepoEnv(ctx context.Context, repoID string) (apitypes.RunEnvListDTO, error) {
	var out apitypes.RunEnvListDTO
	if err := c.get(ctx, "/api/repos/"+url.PathEscape(repoID)+"/env", &out); err != nil {
		return apitypes.RunEnvListDTO{}, err
	}
	return out, nil
}

func (c *HTTPClient) ListMyEnv(ctx context.Context) (apitypes.RunEnvListDTO, error) {
	var out apitypes.RunEnvListDTO
	if err := c.get(ctx, "/api/me/env", &out); err != nil {
		return apitypes.RunEnvListDTO{}, err
	}
	return out, nil
}

func (c *HTTPClient) GetProjectSyncStatus(ctx context.Context, repoID string) (ProjectSyncStatus, error) {
	var out ProjectSyncStatus
	if err := c.get(ctx, "/api/repos/"+url.PathEscape(repoID)+"/github-project-sync", &out); err != nil {
		return ProjectSyncStatus{}, err
	}
	return out, nil
}

func (c *HTTPClient) ResyncProjectSync(ctx context.Context, repoID string) error {
	return c.postJSON(ctx, "/api/repos/"+url.PathEscape(repoID)+"/github-project-sync/resync", nil, nil)
}

// forge-view reads (PRD #1255 M3, D10): the CLI twins of the pulls/CI routes.
// Every method decodes the exact apitypes DTOs the handler serialises (no CLI DTO),
// and every non-2xx is mapped to a documented exit code by the shared get/postJSON
// path (a 429 → ExitUnreachable now that statusError has the case).

func (c *HTTPClient) ListPulls(ctx context.Context, repoID string) ([]apitypes.PullDTO, error) {
	var env struct {
		Pulls []apitypes.PullDTO `json:"pulls"`
	}
	if err := c.get(ctx, "/api/repos/"+url.PathEscape(repoID)+"/pulls", &env); err != nil {
		return nil, err
	}
	return env.Pulls, nil
}

func (c *HTTPClient) GetPull(ctx context.Context, repoID string, iid int64) (apitypes.PullDetailDTO, error) {
	var out apitypes.PullDetailDTO
	path := "/api/repos/" + url.PathEscape(repoID) + "/pulls/" + strconv.FormatInt(iid, 10)
	if err := c.get(ctx, path, &out); err != nil {
		return apitypes.PullDetailDTO{}, err
	}
	return out, nil
}

func (c *HTTPClient) ListCIRuns(ctx context.Context, repoID string, limit int) ([]apitypes.CIRunDTO, string, error) {
	var env struct {
		Runs        []apitypes.CIRunDTO `json:"runs"`
		Unsupported string              `json:"unsupported"`
	}
	path := "/api/repos/" + url.PathEscape(repoID) + "/ci/runs"
	if limit > 0 {
		path += "?limit=" + strconv.Itoa(limit)
	}
	if err := c.get(ctx, path, &env); err != nil {
		return nil, "", err
	}
	return env.Runs, env.Unsupported, nil
}

func (c *HTTPClient) GetCIRun(ctx context.Context, repoID string, runID int64) (apitypes.CIRunDetailDTO, error) {
	var out apitypes.CIRunDetailDTO
	path := "/api/repos/" + url.PathEscape(repoID) + "/ci/runs/" + strconv.FormatInt(runID, 10)
	if err := c.get(ctx, path, &out); err != nil {
		return apitypes.CIRunDetailDTO{}, err
	}
	return out, nil
}

func (c *HTTPClient) CreateCIFixRun(ctx context.Context, repoID, ref string) (CreatedRunResult, error) {
	body := struct {
		Ref string `json:"ref"`
	}{Ref: ref}
	var env struct {
		Run    apitypes.RunDTO `json:"run"`
		Notice string          `json:"notice"`
	}
	if err := c.postJSON(ctx, "/api/repos/"+url.PathEscape(repoID)+"/ci-fix-runs", body, &env); err != nil {
		return CreatedRunResult{}, err
	}
	return CreatedRunResult{RunDTO: env.Run, Notice: env.Notice}, nil
}
