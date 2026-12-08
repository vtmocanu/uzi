// Evals (PRD #4814 M1): the owner's evals, newest first, 50 per server page. A row opens the
// frozen detail at /evals/:id. The list carries the frozen repo_id and issue_iid only (no issue
// title, no updated-at), so the repo label comes from the owner's repo collection with the UUID
// as fallback.

import { useCallback, useEffect, useRef, useState } from "react";
import { Link, useLocation } from "react-router-dom";
import { api } from "../lib/api";
import type { EvalListItem } from "../lib/apiTypes";
import { evalReasonText } from "../lib/evalReasons";
import { Alert, Button, Card, EmptyState, ListSkeleton, PageHeader } from "../components/ui";
import { EvalsIcon, PlusIcon } from "../components/icons";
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

export function Evals() {
  const repoLabel = useRepoLabels();
  // The detail page navigates here after a delete and says so through router state.
  const deleted = (useLocation().state as { evalDeleted?: boolean } | null)?.evalDeleted === true;
  const [rows, setRows] = useState<EvalListItem[]>([]);
  const [cursor, setCursor] = useState<string | undefined>(undefined);
  const [loaded, setLoaded] = useState(false);
  const [loadingMore, setLoadingMore] = useState(false);
  const [error, setError] = useState("");
  // The cursor the next page asks for; a click while a page is loading is ignored.
  const busyRef = useRef(false);

  const loadPage = useCallback((after?: string) => {
    if (busyRef.current) return;
    busyRef.current = true;
    setError("");
    if (after) setLoadingMore(true);
    api
      .listEvals(after)
      .then(
        (page) => {
          setRows((prev) => (after ? [...prev, ...page.evals] : page.evals));
          setCursor(page.next_cursor);
          setLoaded(true);
        },
        (err: unknown) => {
          const text = evalReasonText(err);
          setError(text.nextStep ? `${text.message} ${text.nextStep}` : text.message);
        },
      )
      .finally(() => {
        busyRef.current = false;
        setLoadingMore(false);
      });
  }, []);

  useEffect(() => {
    loadPage();
  }, [loadPage]);

  return (
    <div className="space-y-6">
      <PageHeader
        title="Evals"
        description="Run one issue against two candidate configurations, then compare how their trials did."
        actions={<CreateEvalLink />}
      />

      {deleted && <Alert tone="success" message="Eval deleted." />}
      {error && (
        <div className="space-y-2">
          <Alert message={error} />
          {!loaded && (
            <Button variant="secondary" size="sm" onClick={() => loadPage()}>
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
          <Card flush className="overflow-x-auto">
            <table className="w-full text-left text-sm">
              <caption className="sr-only">Your evals, newest first</caption>
              <thead>
                <tr className="border-b border-edge text-[12.5px] text-muted">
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
                  return (
                    <tr key={row.id} className="hover:bg-raised/40">
                      <td className={TD}>
                        <Link
                          to={`/evals/${encodeURIComponent(row.id)}`}
                          aria-label={`Open eval: ${repo}, issue #${row.issue_iid}`}
                          className="break-all font-medium text-fg underline-offset-2 hover:underline"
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
          </Card>
          <div className="flex flex-wrap items-center gap-3 text-sm text-muted">
            <span role="status">
              {rows.length === 1 ? "1 eval" : `${rows.length} evals`}
              {cursor ? " shown" : ""}
            </span>
            {cursor && (
              <Button variant="secondary" size="sm" disabled={loadingMore} onClick={() => loadPage(cursor)}>
                {loadingMore ? "Loading…" : "Load more"}
              </Button>
            )}
          </div>
        </>
      )}
    </div>
  );
}
