package forgesvc

import (
	"context"
	"errors"
	"log/slog"
	"path"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/prdpath"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRDLinkPatchBatch bounds one repo's candidates per pass. A candidate can stay
// pending indefinitely (an open or unreadable merge request, a locked or unknown
// state, a non-skippable issue error), so "defer the remainder to the next tick" is
// not free: a plain oldest-first LIMIT would re-select the same stuck rows every
// tick and starve every newer merged run behind them.
//
// Instead a pass is one page of a BOUNDED ROTATION. A rotation starts by reading the
// repo's high-water key (GetPRDLinkPatchHighWater) and then walks the eligible rows
// in (created_at, id) order, PRDLinkPatchBatch per pass, from a sentinel below every
// key up to and including that high-water. Rows whose key is above that high-water
// (normally runs created after it was read) wait for the next rotation, so a steady
// arrival of new stuck rows cannot keep extending the walk; an older run that becomes
// eligible mid-rotation, with a key inside the bound, is visited in this rotation if
// the cursor has not yet passed its key, otherwise in the next. Every row still
// pending at the start of a rotation is revisited once per rotation, and a row that
// settles meanwhile simply drops out.
//
// Progress: for a stable eligible set of M rows a rotation takes ceil(M/20) passes.
// With concurrent settlement, a full page can include an overflow row that settles
// before the next pass, leaving one extra empty pass to detect exhaustion and wrap.
// Eventual visitation holds only while passes succeed (an enumeration error or a
// cancelled context leaves the position unchanged or advances only past rows already
// attempted) and rotations complete.
const PRDLinkPatchBatch = 20

// prdPatchKey is a (created_at, id) position in ListPRDLinkPatchCandidates' order.
type prdPatchKey struct {
	createdAt pgtype.Timestamptz
	id        uuid.UUID
}

// prdRotation is one repo's in-progress rotation: rows with key > after and
// key <= hw are still to be visited. An absent map entry means no rotation.
type prdRotation struct {
	after, hw prdPatchKey
}

// prdPatchSentinel is the "before everything" cursor: -infinity sorts below every
// created_at and the nil uuid is the smallest id (the ListRunFetches handler's sentinel).
func prdPatchSentinel() prdPatchKey {
	return prdPatchKey{
		createdAt: pgtype.Timestamptz{InfinityModifier: pgtype.NegativeInfinity, Valid: true},
		id:        uuid.Nil,
	}
}

// SyncPRDLinkPatches rewrites the PRD link in an issue's description once the run
// that moved the file has merged (PRD #72 M5). One call visits at most
// PRDLinkPatchBatch candidates of the repo's current rotation (see PRDLinkPatchBatch).
//
// Only an enumeration failure, or a context cancellation observed before a row is
// attempted, is returned (a context that expires during the page's last row ends the
// pass normally, its position already past that row); a per-candidate
// failure is logged and skipped, so one bad issue cannot stall the repo. Same shape as
// SyncFiledIssueCloses, which is the closest analogue — a small purpose-built
// edge-consuming pass — rather than mr_watch.go, which carries a state machine
// this does not need.
//
// READ-MODIFY-WRITE WINDOW, recorded so it is not rediscovered as a bug: a human
// editing the description between our GetIssue and our write is clobbered. It is
// narrowed to one poller tick and to only the occurrences of this run's own PRD
// path; there is nothing further to do about it without a forge primitive that
// does not exist.
func (s *Service) SyncPRDLinkPatches(ctx context.Context, repoID uuid.UUID, forgeProjectID int64, ch forge.CodeHost, tr forge.IssueTracker) error {
	rot, ok := s.prdRotationFor(repoID)
	if !ok {
		hw, err := s.q.GetPRDLinkPatchHighWater(ctx, repoID)
		if errors.Is(err, pgx.ErrNoRows) {
			s.clearPRDRotation(repoID)
			return nil
		}
		if err != nil {
			return err
		}
		// Not stored yet: a page error or a cancellation before any attempt must leave
		// no rotation behind (state unchanged), so it is stored only once progress is made.
		rot = prdRotation{after: prdPatchSentinel(), hw: prdPatchKey{createdAt: hw.CreatedAt, id: hw.ID}}
	}

	rows, err := s.q.ListPRDLinkPatchCandidates(ctx, store.ListPRDLinkPatchCandidatesParams{
		RepoID:         repoID,
		AfterCreatedAt: rot.after.createdAt,
		AfterID:        rot.after.id,
		HwCreatedAt:    rot.hw.createdAt,
		HwID:           rot.hw.id,
		Lim:            PRDLinkPatchBatch + 1,
	})
	if err != nil {
		return err
	}
	overflow := len(rows) > PRDLinkPatchBatch
	if overflow {
		rows = rows[:PRDLinkPatchBatch]
	}

	var last *prdPatchKey
	for _, c := range rows {
		if ctx.Err() != nil {
			if last != nil {
				s.setPRDRotation(repoID, prdRotation{after: *last, hw: rot.hw})
			}
			return ctx.Err()
		}
		k := prdPatchKey{createdAt: c.CreatedAt, id: c.ID}
		last = &k
		s.patchOnePRDLink(ctx, forgeProjectID, ch, tr, c)
	}

	if overflow {
		s.setPRDRotation(repoID, prdRotation{after: *last, hw: rot.hw})
		return nil
	}
	// The bounded range is exhausted: the next pass reads a fresh high-water.
	s.clearPRDRotation(repoID)
	return nil
}

func (s *Service) prdRotationFor(repoID uuid.UUID) (prdRotation, bool) {
	s.prdPatchMu.Lock()
	defer s.prdPatchMu.Unlock()
	r, ok := s.prdPatchRotation[repoID]
	return r, ok
}

func (s *Service) setPRDRotation(repoID uuid.UUID, r prdRotation) {
	s.prdPatchMu.Lock()
	defer s.prdPatchMu.Unlock()
	if s.prdPatchRotation == nil {
		s.prdPatchRotation = map[uuid.UUID]prdRotation{}
	}
	s.prdPatchRotation[repoID] = r
}

func (s *Service) clearPRDRotation(repoID uuid.UUID) {
	s.prdPatchMu.Lock()
	defer s.prdPatchMu.Unlock()
	delete(s.prdPatchRotation, repoID)
}

// PrunePRDLinkRotation drops rotation state for repos that are no longer polled.
func (s *Service) PrunePRDLinkRotation(seen map[uuid.UUID]struct{}) {
	s.prdPatchMu.Lock()
	defer s.prdPatchMu.Unlock()
	for id := range s.prdPatchRotation {
		if _, ok := seen[id]; !ok {
			delete(s.prdPatchRotation, id)
		}
	}
}

// patchOnePRDLink consumes at most one candidate's edge.
//
// THE ORDER OF THE TERMINAL STATES IS LOAD-BEARING, and this is the safe
// direction: MR state is read BEFORE supersession is consulted, so a superseded
// run whose MR actually merged still gets its patch. Applying supersession first
// would drop it.
//
//  1. GetMergeRequest errors        -> leave the marker; revisited when the rotation reaches it.
//  2. merged                        -> read, rewrite, write, settle.
//  3. closed (unmerged)             -> settle, no patch. The branch is dead, so the
//     moved file never reaches the default branch.
//  4. opened AND superseded         -> settle, no patch. This is what bounds the pass.
//  5. opened, not superseded        -> leave the marker; revisited when the rotation reaches it.
//  6. locked, or an unknown state   -> leave the marker, log.
//
// CASE 6 IS NOT A CATCH-ALL AND IS THE EASY ONE TO GET WRONG. IsKnownMRState
// recognises FOUR states, not three — opened, closed, merged and locked — and
// mr_watch.go records that locked is TRANSIENT DURING MERGE PROCESSING. Folding it
// into case 3 ("any known non-opened state settles") would drop the patch for an MR
// that is about to merge. Settle-without-patch fires on `closed` and nothing else;
// an unknown state is likewise never a settle, because dropping a patch over a
// state we do not understand is strictly worse than one more visit.
//
// FORGE-WRITE FIRST, THEN SETTLE, the ordering mr_watch.go documents. A failed
// settlement leaves the row eligible for a later visit, and a replay can write
// again if the old path still matches the live description (only when no eligible
// old-path occurrence remains does the re-run find zero replacements, settle and log). A declared
// path that ends with the old path, e.g. prds/done/prds/x.md, no longer nests on a
// replay: prdpath.ReplacePath leaves the old path alone where it is the tail of an
// aligned occurrence of the declared path (#5270). Any other eligible match,
// including one elsewhere inside an unusual declared path, can still be rewritten.
//
// RESIDUAL EXPOSURE, recorded rather than discovered later: a run that is
// superseded, whose MR is still open at the tick we settle it, and which merges
// LATER, loses its patch. Narrow — the follow-up run normally moves the PRD itself
// and patches through its own marker — and the alternative is polling an abandoned
// open MR forever, which is the unbounded per-tick forge call the PRD forbids.
func (s *Service) patchOnePRDLink(ctx context.Context, forgeProjectID int64, ch forge.CodeHost, tr forge.IssueTracker, c store.ListPRDLinkPatchCandidatesRow) {
	lg := slog.With("run", c.ID, "issue", c.IssueIid.Int64, "mr", c.MrIid.Int64)

	mr, err := ch.GetMergeRequest(ctx, forgeProjectID, c.MrIid.Int64)
	if err != nil {
		// Case 1. A failed read is not evidence about the MR.
		lg.Warn("PRD link patch: read merge request", "error", err)
		return
	}

	switch {
	case mr.State == forge.MRStateMerged:
		// Case 2 — fall through to the patch below.
	case mr.State == forge.MRStateClosed:
		s.settlePRDLink(ctx, lg, c.ID, "PRD link patch: merge request closed without merging; nothing to patch")
		return
	case mr.State == forge.MRStateOpened && c.Superseded:
		s.settlePRDLink(ctx, lg, c.ID, "PRD link patch: run superseded by a newer run on the same issue")
		return
	case mr.State == forge.MRStateOpened:
		return // Case 5: still in flight, leave the marker.
	default:
		// Case 6: locked, or a state this build does not know.
		lg.Info("PRD link patch: merge request state is not terminal; leaving the marker", "state", mr.State)
		return
	}

	// The declared path was validated at write time (clampWirePRDDonePath), so a
	// failure here means the row predates the validator or was written by something
	// else. Cheap to re-check, and it makes this function's assumption explicit
	// rather than inherited.
	declared := c.PrdDonePath.String
	if err := prdpath.Validate(declared); err != nil {
		s.settlePRDLink(ctx, lg, c.ID, "PRD link patch: stored path does not validate; refusing to patch")
		return
	}

	// THE BINDING. The agent's declaration says WHERE THE FILE WENT. It does not say
	// WHICH LINK TO TOUCH. Targets come from the run's own queue-time issue snapshot,
	// which is forge-authoritative on both creation paths and is neither
	// caller- nor agent-supplied — so an agent can only ever redirect a link the
	// ISSUE ITSELF already carried.
	//
	// THAT BOUND IS THE WHOLE CLAIM, and an earlier version of this comment
	// overstated it by adding "never an unrelated entry in a Related PRDs list".
	// That is false: a Related-PRDs entry IS a link the issue carried. If the
	// snapshot lists several PRDs, a declaration whose basename matches any of them
	// can repoint that one. Bounded — same issue, basename must match, must pass
	// Validate, no disclosure, no cross-tenant reach — so the damage is description
	// integrity, not security. Tightening it further is a design question rather
	// than a fix: uzi has no notion of THE PRD when an issue links several.
	//
	// This gate ALSO makes Decision 12's no-op for a link-less run mechanical rather
	// than prompt-level: a run on an issue with no PRD link has a snapshot with no PRD
	// link, so `linked` is empty and no forge write can happen even if the lead
	// declares a path anyway (PRD #764 made a PRD link optional, so this is the common
	// case now). It is therefore load-bearing for TWO independent decisions. Weakening it to
	// "the path just has to look like a PRD path" would silently revert Decision 12
	// to prompt-only enforcement while appearing to touch only the target choice.
	//
	// It fires BEFORE any network access.
	var targets []string
	base := path.Base(declared)
	for _, l := range prdpath.Links(c.IssueDescription) {
		if path.Base(l) == base {
			targets = append(targets, l)
		}
	}
	if len(targets) == 0 {
		s.settlePRDLink(ctx, lg, c.ID, "PRD link patch: declared path does not correspond to any PRD this issue linked")
		return
	}

	issue, err := tr.GetIssue(ctx, forgeProjectID, c.IssueIid.Int64)
	if err != nil {
		if IssueWriteSkippable(err) {
			s.settlePRDLink(ctx, lg.With("reason", err), c.ID, "PRD link patch skipped on linked repo")
			return
		}
		// Case 1 again: a failed read is not evidence about the description.
		lg.Warn("PRD link patch: read issue", "error", err)
		return
	}

	desc := issue.Description
	changed := 0
	for _, t := range targets {
		out, n := prdpath.ReplacePath(desc, t, declared)
		desc, changed = out, changed+n
	}
	if changed == 0 {
		// One terminal state covering three causes — already patched (including a
		// linked path that survives only as the protected tail of the declared path),
		// a human edited it, or the link was already under prds/done/ — because the action is the
		// same and distinguishing them would need evidence we do not have.
		s.settlePRDLink(ctx, lg, c.ID, "PRD link patch: live description has no eligible occurrence of the linked PRD path")
		return
	}

	if err := tr.UpdateIssueDescription(ctx, forgeProjectID, c.IssueIid.Int64, desc); err != nil {
		if IssueWriteSkippable(err) {
			s.settlePRDLink(ctx, lg.With("reason", err), c.ID, "PRD link patch skipped on linked repo")
			return
		}
		// Leave the marker: the write is what we are retrying.
		lg.Warn("PRD link patch: update issue description", "error", err)
		return
	}
	s.settlePRDLink(ctx, lg, c.ID, "PRD link patched")
	lg.Info("PRD link patch applied", "path", declared, "changed", changed)
}

// settlePRDLink consumes the edge and logs why. A settle failure is logged and not
// propagated: the forge write (if any) already happened, and the failed settlement
// leaves the row eligible for a later visit, whose replay can write again if the old
// path still matches the live description. An old-path occurrence that is the tail of
// an aligned declared-path occurrence is not such a match (see prdpath.ReplacePath).
func (s *Service) settlePRDLink(ctx context.Context, lg *slog.Logger, runID uuid.UUID, reason string) {
	if _, err := s.q.SettlePRDLinkPatch(ctx, runID); err != nil {
		lg.Error("PRD link patch: settle marker", "error", err)
		return
	}
	lg.Info(reason)
}
