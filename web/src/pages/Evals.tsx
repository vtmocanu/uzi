// Evals (PRD #4814 M1): the owner's evals, newest first, 50 per server page. A row opens the
// frozen detail at /evals/:id. The list carries the frozen repo_id and issue_iid only (no issue
// title, no updated-at), so the repo label comes from the owner's repo collection with the UUID
// as fallback.

import { useCallback, useEffect, useRef, useState } from "react";
import { Link, useLocation, useNavigate } from "react-router-dom";
import { api } from "../lib/api";
import type { EvalListItem } from "../lib/apiTypes";
import { evalReasonText } from "../lib/evalReasons";
import { Alert, Button, Card, EmptyState, ListSkeleton, PageHeader } from "../components/ui";
import { EvalsIcon, PlusIcon } from "../components/icons";
import { useOptionalAuth } from "../auth/AuthContext";
import { EvalComparisonPanel } from "./evals/EvalComparisonPanel";
import { EvalStatusBadge, humanReason, LINK_BUTTON_CLASS, LocalTime, useRepoLabels } from "./evals/evalParts";

function CreateEvalLink() {
  return (
    <Link to="/evals/new" className={LINK_BUTTON_CLASS}>
      <PlusIcon /> Create eval
    </Link>
  );
}

const TH = "px-4 py-3 font-medium whitespace-nowrap";
const TD = "px-4 py-3 align-top";
const MAX_SELECTED = 50;

export function Evals() {
  const ownerID = useOptionalAuth()?.user?.id;
  return <OwnerEvals key={ownerID} ownerID={ownerID} />;
}

function OwnerEvals({ ownerID }: { ownerID?: string }) {
  const repoLabel = useRepoLabels();
  const navigate = useNavigate();
  const location = useLocation();
  // The detail page navigates here after a delete and says so through router state. The notice is
  // read once, then the state is cleared so a reload or a back-and-forward does not repeat it.
  const hasDeletedState = (location.state as { evalDeleted?: boolean } | null)?.evalDeleted === true;
  const [deleted] = useState(hasDeletedState);
  useEffect(() => {
    if (hasDeletedState) navigate(".", { replace: true, state: null });
  }, [hasDeletedState, navigate]);
  // "Try again" disappears once clicked; focus moves to the page heading rather than <body>.
  const headingRef = useRef<HTMLHeadingElement>(null);
  const [rows, setRows] = useState<EvalListItem[]>([]);
  const [cursor, setCursor] = useState<string | undefined>(undefined);
  const [loaded, setLoaded] = useState(false);
  const [loadingMore, setLoadingMore] = useState(false);
  const [error, setError] = useState("");
  const [selected, setSelected] = useState<string[]>([]);
  const pendingPage = useRef<AbortController>(null);
  const loadMoreRef = useRef<HTMLButtonElement>(null);
  const pageSummaryRef = useRef<HTMLSpanElement>(null);

  function toggleSelection(id: string) {
    setSelected((ids) => {
      if (ids.includes(id)) return ids.filter((selectedId) => selectedId !== id);
      return ids.length < MAX_SELECTED ? [...ids, id] : ids;
    });
  }

  const loadPage = useCallback((after?: string) => {
    if (pendingPage.current) return;
    const controller = new AbortController();
    pendingPage.current = controller;
    setError("");
    if (after) setLoadingMore(true);
    api
      .listEvals(after, controller.signal)
      .then(
        (page) => {
          if (controller.signal.aborted) return;
          setRows((prev) => (after ? [...prev, ...page.evals] : page.evals));
          if (!page.next_cursor && document.activeElement === loadMoreRef.current) {
            pageSummaryRef.current?.focus();
          }
          setCursor(page.next_cursor);
          setLoaded(true);
        },
        (err: unknown) => {
          if (controller.signal.aborted) return;
          const text = evalReasonText(err);
          setError(text.nextStep ? `${text.message} ${text.nextStep}` : text.message);
        },
      )
      .finally(() => {
        if (controller.signal.aborted) return;
        pendingPage.current = null;
        setLoadingMore(false);
      });
  }, []);

  useEffect(() => {
    loadPage();
    return () => {
      pendingPage.current?.abort();
      pendingPage.current = null;
    };
  }, [loadPage]);

  return (
    <div className="space-y-6">
      <PageHeader
        titleNode={
          <h1 ref={headingRef} tabIndex={-1} className="text-xl font-semibold tracking-tight outline-hidden">
            Evals
          </h1>
        }
        description="Run one issue against two candidate configurations, then compare how their trials did."
        actions={<CreateEvalLink />}
      />

      {deleted && <Alert tone="success" message="Eval deleted." />}
      {error && (
        <div className="space-y-2">
          <Alert message={error} />
          {!loaded && (
            <Button
              variant="secondary"
              size="sm"
              onClick={() => {
                headingRef.current?.focus();
                loadPage();
              }}
            >
              Try again
            </Button>
          )}
        </div>
      )}

      {!loaded ? (
        !error && <ListSkeleton rows={4} />
      ) : rows.length === 0 ? (
        <EmptyState
          icon={<EvalsIcon />}
          title="No evals yet"
          description="An eval freezes one open issue and runs it under two candidate configurations, so you can compare the results side by side."
          action={<CreateEvalLink />}
        />
      ) : (
        <>
          <EvalComparisonPanel ownerID={ownerID} selected={selected} rows={rows} repoLabel={repoLabel} />
          <Card flush>
            {/* Scrolls sideways on a narrow screen; focusable so a keyboard user can reach the
                columns past the edge. */}
            <div
              role="region"
              aria-label="Eval list"
              tabIndex={0}
              data-testid="eval-list-scroller"
              className="overflow-x-auto rounded-xl"
            >
              <table className="w-full text-left text-sm">
                <caption className="sr-only">Your evals, newest first</caption>
                <thead>
                  <tr className="border-b border-edge text-[12.5px] text-muted">
                    <th scope="col" className={TH}>Select</th>
                    <th scope="col" className={TH}>Repo</th>
                    <th scope="col" className={TH}>Issue</th>
                    <th scope="col" className={TH}>Status</th>
                    <th scope="col" className={TH}>Revision</th>
                    <th scope="col" className={TH}>Created</th>
                    <th scope="col" className={TH}>Reason</th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-edge">
                  {rows.map((row) => {
                    const repo = repoLabel(row.repo_id);
                    const checked = selected.includes(row.id);
                    return (
                      <tr key={row.id} className="hover:bg-raised/40">
                        <td className={TD}>
                          <input
                            type="checkbox"
                            aria-label={`Select eval: ${repo}, issue #${row.issue_iid}, ${row.id}`}
                            aria-describedby="eval-selection-limit"
                            checked={checked}
                            disabled={!checked && selected.length >= MAX_SELECTED}
                            onChange={() => toggleSelection(row.id)}
                            className="size-4 accent-brand"
                          />
                        </td>
                        <td className={`${TD} min-w-40`}>
                          <Link
                            to={`/evals/${encodeURIComponent(row.id)}`}
                            aria-label={`Open eval: ${repo}, issue #${row.issue_iid}`}
                            className="break-words font-medium text-fg underline-offset-2 hover:underline"
                          >
                            {repo}
                          </Link>
                        </td>
                        <td className={TD}>
                          <Link
                            to={`/repos/${encodeURIComponent(row.repo_id)}/issues/${row.issue_iid}`}
                            className="whitespace-nowrap text-muted underline-offset-2 hover:text-fg hover:underline"
                          >
                            #{row.issue_iid}
                          </Link>
                        </td>
                        <td className={TD}>
                          <EvalStatusBadge status={row.status} />
                        </td>
                        <td className={`${TD} tabular-nums text-muted`}>{row.revision}</td>
                        <td className={`${TD} whitespace-nowrap text-muted`}>
                          <LocalTime iso={row.created_at} />
                        </td>
                        <td className={`${TD} text-muted`}>{row.failure_reason ? humanReason(row.failure_reason) : ""}</td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>
          </Card>
          <div className="flex flex-wrap items-center gap-3 text-sm text-muted">
            <span role="status" tabIndex={-1} ref={pageSummaryRef}>
              {rows.length === 1 ? "1 eval" : `${rows.length} evals`}
              {cursor ? " shown" : ""}
            </span>
            {cursor && (
              <Button
                ref={loadMoreRef}
                variant="secondary"
                size="sm"
                aria-disabled={loadingMore}
                className="aria-disabled:cursor-not-allowed aria-disabled:opacity-50"
                onClick={() => loadPage(cursor)}
              >
                {loadingMore ? "Loading…" : "Load more"}
              </Button>
            )}
          </div>
        </>
      )}
    </div>
  );
}
