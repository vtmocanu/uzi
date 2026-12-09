package forge

// forgejo_mr.go is the Forgejo merge-request seam: GetMergeRequest, the PR-comment
// stitch across issue-notes and pull reviews, and the reply/resolve mutations.

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	gitea "code.gitea.io/sdk/gitea"
)

func (f *forgejo) GetMergeRequest(ctx context.Context, projectID, mrIID int64) (MergeRequest, error) {
	c, err := f.newClient(ctx)
	if err != nil {
		return MergeRequest{}, err
	}
	slug, err := f.repoSlugFor(c, projectID)
	if err != nil {
		return MergeRequest{}, err
	}
	pr, _, err := c.GetPullRequest(slug.owner, slug.repo, mrIID)
	if err != nil {
		return MergeRequest{}, f.wrapErr("get merge request", err)
	}
	return toForgejoMergeRequest(pr), nil
}

// toForgejoMergeRequest maps a gitea PullRequest onto the neutral MergeRequest.
// Forgejo's PR index (json "number") is GitLab's iid, and its state vocabulary
// differs — see forgejoMRState.
func toForgejoMergeRequest(pr *gitea.PullRequest) MergeRequest {
	return MergeRequest{
		IID:      pr.Index,
		State:    forgejoMRState(pr),
		WebURL:   pr.HTMLURL,
		MergedAt: copyTime(pr.Merged),
		ClosedAt: copyTime(pr.Closed),
	}
}

// forgejoMRState maps a Forgejo PR onto the neutral MRState* vocabulary. Forgejo
// says "open"/"closed" (not GitLab's "opened") and carries merged separately, so a
// merged PR is state="closed" with merged=true — verified live on 16.0.0. Merged
// therefore wins over closed. Forgejo has no "locked" lifecycle state (IsLocked is
// a separate flag, not a state), so MRStateLocked is never produced. An unknown
// state passes through verbatim; IsKnownMRState then ignores it, so a transient
// forge glitch cannot poison the MR-close watcher's baseline.
func forgejoMRState(pr *gitea.PullRequest) string {
	if pr.HasMerged {
		return MRStateMerged
	}
	switch pr.State {
	case gitea.StateOpen:
		return MRStateOpened
	case gitea.StateClosed:
		return MRStateClosed
	default:
		return string(pr.State)
	}
}

// forgejoMRCommentsBudgetBytes is the aggregate response-body budget of ONE
// ListMergeRequestComments call (every request it makes: repo lookup, issue
// notes, review pages, the settings probe and each per-review comment fetch). It
// reuses the responseLedger mechanism, so an exhausted budget is refused by the
// transport before the next request. A package var so tests can lower it.
var forgejoMRCommentsBudgetBytes int64 = 128 << 20

// forgejoReviewsMaxPages bounds the review-list scan: 20 pages is 1000 reviews at
// the default page size, which also bounds the per-review comment fan-out that
// follows. A PR needing more fails closed instead of returning a partial list. A
// package var so tests can lower it.
var forgejoReviewsMaxPages = 20

// forgejoReviewTotalRE is the only X-Total-Count shape the review loop trusts:
// one to eighteen ASCII digits (fits int64, no sign, no whitespace).
var forgejoReviewTotalRE = regexp.MustCompile(`^[0-9]{1,18}$`)

// forgejoReviewTotal reads X-Total-Count from a list response. It is known only
// for exactly one header value of the strict digit shape; anything else is
// unknown for that page. The raw value is never returned or put in an error.
func forgejoReviewTotal(resp *gitea.Response) (int64, bool) {
	if resp == nil || resp.Response == nil {
		return 0, false
	}
	vals := resp.Header.Values("X-Total-Count")
	if len(vals) != 1 || !forgejoReviewTotalRE.MatchString(vals[0]) {
		return 0, false
	}
	n, err := strconv.ParseInt(vals[0], 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// ListMergeRequestComments returns a PR's human + review-bot comments oldest-first
// (PRD #700). Forgejo/Gitea splits MR feedback across two surfaces, so the driver
// reads both (mirroring the existing ListIssueComments / pull-review calls):
//   - ListIssueComments on the PR index → the top-level conversation notes (summary
//     state, no diff anchor). A PR shares its issue index, so this is the same call
//     ListIssueComments uses for issues.
//   - ListPullReviews → each review's summary Body (non-empty only), and
//     ListPullReviewComments per review → the inline diff comments (Path/Line,
//     ReplyID = the review-comment id, HeadSHA from the comment/review commit id).
//
// ResolveID stays EMPTY on every comment: Forgejo has no resolvable-thread concept
// this feature uses (resolve is a documented no-op — see ResolveMergeRequestThread).
// Gitea's comment/review endpoints return no forge system notes, so no D2 filter is
// needed; the driver sorts the merged list by CreatedAt for oldest-first (D8).
// Each surface gets its own id namespace (CommentNSIssueComment, CommentNSReview,
// CommentNSReviewComment). Separate namespaces are safe even where the server
// shares a table: a split never merges sequences, so no id can be misordered.
//
// The review list is read by count, not by Link header. Forgejo v16 and v17
// paginate GET /pulls/{n}/reviews (page, limit) and set X-Total-Count, but never
// send a Link header, so the SDK's resp.NextPage is always 0 there and trusting it
// would return only the oldest page of reviews. The loop ignores NextPage and
// ends on the first of: the count is 0; the pages requested so far cover the
// count (page*eff >= X-Total-Count, where eff is the server's effective page size
// min(forgejoPerPage, max_response_items from GET /settings/api)). Anything
// else (no usable count, count above forgejoReviewsMaxPages*eff, an
// inconsistent page, or the page cap reached before the read ended) is an error
// with no list: completeness that cannot be shown is never reported as a result.
//
// The server drops other users' PENDING reviews AFTER slicing a page, while
// X-Total-Count counts the unfiltered rows. A page can therefore be short or
// empty while later pages still hold reviews, so a short page never ends the read.
//
// Trust model. Body, count and settings come from the PAT-authenticated forge,
// the source of truth. An OVERSTATED effective page size (max_response_items
// larger than the server actually serves per page) can end the scan early and
// silently drop reviews. That is not detectable in-band, because short pages are
// legitimate. Causes are a misreporting forge or a settings change mid-read; both
// are accepted residuals. An understated X-Total-Count likewise ends the scan
// early. An UNDERSTATED page size never ends the scan early: it only delays
// termination or hits the cap and errors, and a server serving more rows than eff
// on any page read so far trips the page-larger-than-eff error. Honest-forge race residual: a delete plus a
// create between pages leaves the count unchanged and can skip a row, which the
// advance-only per-namespace watermark (ADR-1199) may then pass permanently. Same
// class as #5000.
//
// The whole call shares one 128 MiB response budget (forgejoMRCommentsBudgetBytes)
// through the responseLedger transport path; an overflow returns a
// ResponseTooLargeError and never a partial list. This is the only budgeted
// MR-comment reader (the GitLab driver uses plain paginate).
func (f *forgejo) ListMergeRequestComments(ctx context.Context, projectID, mrIID int64) ([]MRComment, error) {
	const op = "list merge request comments"
	// The call must stay serial: ledger.remaining is not atomic.
	ledger := &responseLedger{remaining: forgejoMRCommentsBudgetBytes}
	state := ledger.state(forgejoMaxResponseBytes)
	c, err := f.newClient(withResponseLimit(ctx, state))
	if err != nil {
		return nil, err
	}
	// flagErr reports a budget overflow or forced content encoding recorded by the
	// transport. It runs after every SDK call and before the call's own error is
	// looked at: the SDK can discard or fold the read error of an overflowed body.
	flagErr := func() error {
		if state.overflow.Load() {
			return f.wrapErr(op, mrOverflowError(state.err()))
		}
		if state.unsupportedEncoding.Load() {
			return f.wrapErr(op, &bodyReadError{category: "unsupported content encoding"})
		}
		return nil
	}
	// fail is flagErr, then the call's own error.
	fail := func(err error) error {
		if e := flagErr(); e != nil {
			return e
		}
		if err != nil {
			return f.wrapErr(op, err)
		}
		return nil
	}
	slug, err := f.repoSlugFor(c, projectID)
	if e := flagErr(); e != nil {
		return nil, e
	}
	if err != nil {
		return nil, err
	}

	var out []MRComment

	// Top-level conversation notes (the PR shares its issue index).
	icOpt := gitea.ListIssueCommentOptions{ListOptions: gitea.ListOptions{Page: 1, PageSize: forgejoPerPage}}
	for page := 0; ; {
		page++
		comments, resp, err := c.ListIssueComments(slug.owner, slug.repo, mrIID, icOpt)
		if e := fail(err); e != nil {
			return nil, e
		}
		var batch []MRComment
		for _, cm := range comments {
			if cm == nil {
				continue
			}
			mc := MRComment{ID: cm.ID, IDNamespace: CommentNSIssueComment, Body: cm.Body, CreatedAt: cm.Created, ReviewState: ReviewCommentSummary}
			if cm.Poster != nil {
				mc.AuthorForgeUserID = cm.Poster.ID
				mc.AuthorUsername = cm.Poster.UserName
			}
			batch = append(batch, mc)
		}
		if len(out)+len(batch) > maxForgeItems {
			return nil, f.wrapErr(op, forgePaginationCapErr("item", maxForgeItems))
		}
		out = append(out, batch...)
		if resp.NextPage == 0 {
			break
		}
		if page >= maxForgePages {
			return nil, f.wrapErr(op, forgePaginationCapErr("page", maxForgePages))
		}
		icOpt.Page = resp.NextPage
	}

	// Phase 1: collect every review. The loop ends on X-Total-Count, never on
	// resp.NextPage (see the doc comment: no Link header on Forgejo v16/v17).
	// eff is the server's effective page size; it is fetched lazily, at most once,
	// and only after a page reports a count above zero. It stays unknown when the
	// settings call fails, returns null, or reports a value below 1; that is not an
	// error by itself, it only removes the early exit (the page cap then errors).
	var (
		reviews    []*gitea.PullReview
		eff        = forgejoPerPage
		effKnown   bool
		effTried   bool
		maxTotal   int64 // largest count seen on an earlier page
		maxPageLen int   // largest raw page length seen so far
		readEnded  bool
	)
	for p := 1; p <= forgejoReviewsMaxPages; p++ {
		revOpt := gitea.ListPullReviewsOptions{ListOptions: gitea.ListOptions{Page: p, PageSize: forgejoPerPage}}
		pageReviews, resp, err := c.ListPullReviews(slug.owner, slug.repo, mrIID, revOpt)
		if e := fail(err); e != nil {
			return nil, e
		}
		total, totalKnown := forgejoReviewTotal(resp)
		if totalKnown && total < maxTotal {
			return nil, f.wrapErr(op, errors.New("review count decreased during pagination"))
		}
		if totalKnown {
			maxTotal = total
		}
		// A page larger than the effective size cannot be a real page; with eff
		// unknown the requested size is the only bound.
		maxPageLen = max(maxPageLen, len(pageReviews))
		if len(pageReviews) > eff {
			return nil, f.wrapErr(op, errors.New("review page larger than the effective page size"))
		}
		var kept []*gitea.PullReview
		for _, r := range pageReviews {
			if r != nil {
				kept = append(kept, r)
			}
		}
		if len(out)+len(reviews)+len(kept) > maxForgeItems {
			return nil, f.wrapErr(op, forgePaginationCapErr("item", maxForgeItems))
		}
		reviews = append(reviews, kept...)
		if !totalKnown {
			continue
		}
		if total == 0 {
			readEnded = true
			break
		}
		if !effTried {
			effTried = true
			settings, _, serr := c.GetGlobalAPISettings()
			if e := flagErr(); e != nil {
				return nil, e
			}
			if serr == nil && settings != nil && settings.MaxResponseItems >= 1 {
				eff = min(forgejoPerPage, settings.MaxResponseItems)
				effKnown = true
			}
			// eff just became known: every page already read must fit it too.
			if effKnown && maxPageLen > eff {
				return nil, f.wrapErr(op, errors.New("review page larger than the effective page size"))
			}
		}
		if effKnown {
			if total > int64(forgejoReviewsMaxPages)*int64(eff) {
				return nil, f.wrapErr(op, errors.New("review count exceeds the bounded review page limit"))
			}
			if int64(p)*int64(eff) >= total {
				readEnded = true
				break
			}
		}
	}
	if !readEnded {
		return nil, f.wrapErr(op, fmt.Errorf("review pagination did not complete within %d pages", forgejoReviewsMaxPages))
	}

	// Phase 2: a non-empty review Body is a review-summary comment; each review's
	// inline comments carry the diff anchor and the reply id.
	for _, r := range reviews {
		var batch []MRComment
		if r.Body != "" {
			mc := MRComment{ID: r.ID, IDNamespace: CommentNSReview, Body: r.Body, CreatedAt: r.Submitted, HeadSHA: r.CommitID, ReviewState: ReviewCommentSummary}
			if r.Reviewer != nil {
				mc.AuthorForgeUserID = r.Reviewer.ID
				mc.AuthorUsername = r.Reviewer.UserName
			}
			batch = append(batch, mc)
		}
		reviewComments, _, err := c.ListPullReviewComments(slug.owner, slug.repo, mrIID, r.ID)
		if e := fail(err); e != nil {
			return nil, e
		}
		for _, rc := range reviewComments {
			if rc == nil {
				continue
			}
			mc := MRComment{
				ID:          rc.ID,
				IDNamespace: CommentNSReviewComment,
				Body:        rc.Body,
				CreatedAt:   rc.Created,
				HeadSHA:     rc.CommitID,
				ReplyID:     strconv.FormatInt(rc.ID, 10),
				ReviewState: ReviewCommentInline,
			}
			if rc.Reviewer != nil {
				mc.AuthorForgeUserID = rc.Reviewer.ID
				mc.AuthorUsername = rc.Reviewer.UserName
			}
			if rc.Path != "" {
				path := rc.Path
				mc.Path = &path
			}
			if rc.LineNum != 0 {
				line := int(rc.LineNum) //nolint:gosec // G115: a review-comment line number from the forge; cannot realistically exceed int range
				mc.Line = &line
			}
			batch = append(batch, mc)
		}
		if len(out)+len(batch) > maxForgeItems {
			return nil, f.wrapErr(op, forgePaginationCapErr("item", maxForgeItems))
		}
		out = append(out, batch...)
	}

	if e := flagErr(); e != nil {
		return nil, e
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

// ReplyMergeRequestComment posts an in-thread reply to the review comment
// identified by replyID (a review-comment id from ListMergeRequestComments).
func (f *forgejo) ReplyMergeRequestComment(ctx context.Context, projectID, mrIID int64, replyID, body string) error {
	c, err := f.newClient(ctx)
	if err != nil {
		return err
	}
	slug, err := f.repoSlugFor(c, projectID)
	if err != nil {
		return err
	}
	commentID, err := strconv.ParseInt(strings.TrimSpace(replyID), 10, 64)
	if err != nil {
		return fmt.Errorf("forgejo: reply merge request comment: invalid reply id %q", replyID)
	}
	if _, _, err := c.CreatePullReviewCommentReply(slug.owner, slug.repo, mrIID, commentID,
		gitea.CreatePullReviewCommentReplyOptions{Body: body}); err != nil {
		return f.wrapErr("reply merge request comment", err)
	}
	return nil
}

// ResolveMergeRequestThread is a documented no-op on Forgejo: per PRD #700 this
// driver is reply-only and never resolves a thread, so it returns
// ErrResolveUnsupported for the worker to swallow. MRComment.ResolveID is
// correspondingly always empty on Forgejo, so a caller keyed on it never reaches
// here with a real anchor; the sentinel also covers a caller that tries anyway.
func (f *forgejo) ResolveMergeRequestThread(context.Context, int64, int64, string) error {
	return ErrResolveUnsupported
}

func (*forgejo) ResolveDraftRepository(context.Context, int64) (DraftRepository, error) {
	return DraftRepository{}, ErrUnsupported
}

func (*forgejo) CreateDraftMergeRequest(context.Context, DraftRepository, DraftMergeRequestInput) (DraftMergeRequest, error) {
	return DraftMergeRequest{}, ErrUnsupported
}

func (*forgejo) GetDraftMergeRequest(context.Context, DraftRepository, int64) (DraftMergeRequest, error) {
	return DraftMergeRequest{}, ErrUnsupported
}

func (*forgejo) ListDraftCheckRuns(context.Context, DraftRepository, string) ([]DraftCheckRun, error) {
	return nil, ErrUnsupported
}

func (*forgejo) ListMergeRequestsBySourceHead(context.Context, DraftRepository, string) ([]DraftMergeRequest, error) {
	return nil, ErrUnsupported
}

func (*forgejo) CloseMergeRequest(context.Context, DraftRepository, DraftMergeRequest) (DraftMergeRequest, error) {
	return DraftMergeRequest{}, ErrUnsupported
}

func (*forgejo) AddEvaluationLabel(context.Context, DraftRepository, DraftMergeRequest) error {
	return ErrUnsupported
}
