package workersvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/termsafe"
)

// Issue #5338: what the server does with a run that proceeded past an exhausted REVISE (see
// cross_check_exhausted.go). At completion its proposal is filed or kept private, and its branch,
// checkpoint and held ref are never published.

const (
	// proceededProposalNotice heads the body of a proposal a proceeded run files. It is a server
	// constant: it carries no findings and no counts.
	proceededProposalNotice = "The plan checker did not approve the plan before its automatic revisions ran out.\n\n"
	// proceededPrivateHeader heads a proposal kept in the run's report instead.
	proceededPrivateHeader = "Proposal kept private and not filed as an issue: the plan checker did not approve the plan before its automatic revisions ran out."
)

// completedProposal says what a completed report's proposal may become. The zero value files nothing.
type completedProposal struct {
	file      bool        // file it once the completion commits
	proceeded bool        // the filed body carries proceededProposalNotice
	private   pgtype.Text // kept as report_md instead, with no forge call
}

// decideCompletedProposal reads the proceeded round through q, the completion's transaction, before
// the completion is written. A read error fails the report, so the worker retries.
func decideCompletedProposal(ctx context.Context, q Store, run store.Run, req StateRequest) (completedProposal, error) {
	if req.Proposal == nil {
		return completedProposal{}, nil
	}
	var findings []byte
	proceeded := false
	if run.Kind == runkind.Prompt { // only a prompt run can proceed
		raw, err := q.GetProceededPlanCrossCheckFindings(ctx, run.ID)
		switch {
		case err == nil:
			findings, proceeded = raw, true
		case !errors.Is(err, pgx.ErrNoRows):
			return completedProposal{}, fmt.Errorf("read proceeded plan check: %w", err)
		}
	}
	if !reportProvesEmptyDiff(req) {
		slog.Warn("proposal not filed: the completed report does not prove an empty diff", "run_id", run.ID, "proceeded", proceeded)
		return completedProposal{}, nil
	}
	if proceeded && !errorFreeCrossCheckFindings(findings) {
		return completedProposal{private: privateProposalReport(req.Proposal)}, nil
	}
	return completedProposal{file: true, proceeded: proceeded}, nil
}

// reportProvesEmptyDiff is the positive proof filing needs, read from the report as the worker sent
// it: it says report_only and names no branch, head or merge request.
func reportProvesEmptyDiff(req StateRequest) bool {
	return req.ReportOnly != nil && *req.ReportOnly && req.Branch == nil && req.Head == nil &&
		req.CompletionFinalHead == nil && req.MrIID == nil && req.MrWebURL == nil
}

// errorFreeCrossCheckFindings reports whether the proceeded round's findings are readable and hold
// no error item. Findings the grant would not have accepted count as error-bearing.
func errorFreeCrossCheckFindings(raw []byte) bool {
	if !completeCrossCheckFindings(raw) {
		return false
	}
	var findings struct {
		Items []struct {
			Severity string `json:"severity"`
		} `json:"items"`
	}
	if json.Unmarshal(raw, &findings) != nil {
		return false
	}
	for _, item := range findings.Items {
		if item.Severity == "error" {
			return false
		}
	}
	return true
}

// privateProposalReport is the report_md of a proposal that is not filed. Title and body are
// scrubbed whole before the combined text is cut to the report limit (see scrubThenBound). It needs
// no schedule, so it works after the schedule is deleted.
func privateProposalReport(p *ProposalPayload) pgtype.Text {
	text := strings.Join([]string{proceededPrivateHeader, ScrubUntrustedText(p.Title), ScrubUntrustedText(p.Body)}, "\n\n")
	return pgconv.TextOrNull(termsafe.SanitizeBounded(text, ReviewSummaryMaxBytes))
}

// payload is the proposal to hand to maybeFileProposal, nil when nothing is to be filed.
func (d completedProposal) payload(run store.Run, p *ProposalPayload) *ProposalPayload {
	if !d.file {
		return nil
	}
	if !d.proceeded {
		return clampWireProposal(run, p)
	}
	clamped := clampWireProposalBounded(run, p, ProposalBodyMaxBytes-len(proceededProposalNotice))
	if clamped != nil {
		clamped.Body = strings.TrimSpace(proceededProposalNotice + clamped.Body)
	}
	return clamped
}

// proceededReader is the one read publicationExcluded needs.
type proceededReader interface {
	RunPlanProceeded(context.Context, uuid.UUID) (bool, error)
}

// publicationExcluded reports whether run's work must not become a held or terminal ref: it
// proceeded past an exhausted REVISE, or it failed because its empty diff was not proven on a
// worker (wkr) that knows issues-mode runs must publish nothing.
func publicationExcluded(ctx context.Context, q proceededReader, wkr store.Worker, run store.Run) (bool, error) {
	if run.FailOrigin.Valid && run.FailOrigin.String == "prompt_publication_unverified" &&
		slices.Contains(wkr.ProtocolCapabilities, capability.IssuesModeProceedV1) {
		return true, nil
	}
	proceeded, err := q.RunPlanProceeded(ctx, run.ID)
	if err != nil {
		return false, fmt.Errorf("read proceeded plan check: %w", err)
	}
	return proceeded, nil
}
