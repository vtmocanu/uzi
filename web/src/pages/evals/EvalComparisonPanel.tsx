import { useEffect, useRef, useState, type FormEvent } from "react";
import { api } from "../../lib/api";
import { ApiError } from "../../lib/apiError";
import type { EvalComparison, EvalComparisonSelector, EvalListItem, EvalWeights } from "../../lib/apiTypes";
import { evalReasonText } from "../../lib/evalReasons";
import { Alert, Button, Card } from "../../components/ui";
import { comparisonWeightFields, EvalComparisonResults } from "./EvalComparisonResults";

interface ReadState {
  selector: EvalComparisonSelector;
  loading: boolean;
  result?: EvalComparison;
  error?: string;
}

type WriteState = { status: "saving" | "saved" } | { status: "failed"; error: string };

function failureText(err: unknown) {
  const { message, nextStep } = evalReasonText(err);
  const status = err instanceof ApiError ? ` (HTTP ${err.status})` : "";
  return `${message}${status}${nextStep ? ` ${nextStep}` : ""}`;
}

export function EvalComparisonPanel({ selected, rows, repoLabel }: {
  selected: readonly string[];
  rows: EvalListItem[];
  repoLabel: (id: string) => string;
}) {
  const [readState, setReadState] = useState<ReadState>();
  const [explicit, setExplicit] = useState<EvalComparisonSelector>();
  const [writeState, setWriteState] = useState<WriteState>();
  const active = useRef<{ selector: EvalComparisonSelector; controller: AbortController }>(null);
  const writing = useRef(false);
  const mounted = useRef(false);
  const heading = useRef<HTMLHeadingElement>(null);

  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
      active.current?.controller.abort();
    };
  }, []);

  function read(selector: EvalComparisonSelector) {
    active.current?.controller.abort();
    const controller = new AbortController();
    active.current = { controller, selector };
    setReadState((previous) => ({
      selector,
      loading: true,
      result: previous?.selector === selector ? previous.result : undefined,
    }));
    void api.compareEvals(selector, controller.signal).then(
      (result) => {
        if (!controller.signal.aborted) setReadState({ selector, loading: false, result });
      },
      (err: unknown) => {
        if (!controller.signal.aborted) setReadState({ selector, loading: false, error: failureText(err) });
      },
    );
  }

  function activate(selector: EvalComparisonSelector) {
    heading.current?.focus();
    read(selector);
  }

  async function saveWeights(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (writing.current || !readState?.result || readState.loading) return;
    const form = event.currentTarget;
    const values = new FormData(form);
    const weights: EvalWeights = {
      quality: Number(values.get("quality")),
      cost: Number(values.get("cost")),
      active_time: Number(values.get("active_time")),
    };
    if (Object.values(weights).every((weight) => weight === 0)) {
      setWriteState({ status: "failed", error: "Enter a weight greater than zero for at least one term." });
      return;
    }
    writing.current = true;
    setWriteState({ status: "saving" });
    try {
      await api.putEvalWeights(weights);
      if (mounted.current) {
        setWriteState({ status: "saved" });
        // The PUT is owner-wide. The selector may have changed while it was pending.
        if (active.current) read(active.current.selector);
      }
    } catch (err) {
      if (mounted.current) setWriteState({ status: "failed", error: failureText(err) });
    } finally {
      writing.current = false;
    }
  }

  const result = readState?.result;
  const fingerprint = readState?.selector.fingerprint;
  const explicitIDs = readState?.selector.ids;
  const weightsBusy = writeState?.status === "saving" || !!readState?.loading;

  return (
    <section aria-labelledby="eval-comparison-title" className="space-y-4">
      <Card>
        <h2 id="eval-comparison-title" ref={heading} tabIndex={-1} className="text-lg font-semibold">Compare evals</h2>
        <p id="eval-selection-limit" className="mt-1 text-sm text-muted">Select up to 50 evals from the list. Selections stay checked when you load more.</p>
        <div className="mt-3 flex flex-wrap items-center gap-3">
          <Button
            disabled={selected.length === 0}
            onClick={() => {
              const selector = { ids: selected };
              setExplicit(selector);
              activate(selector);
            }}
          >Compare selected evals</Button>
          <span role="status" className="text-sm">{selected.length} of 50 selected</span>
        </div>

        {readState && (
          <div className="mt-4 space-y-3">
            <p className="text-sm [overflow-wrap:anywhere]">
              Active selector: {fingerprint ? `Fingerprint · ${fingerprint}` : `Explicit IDs · ${explicitIDs?.length} selected`}
            </p>
            {explicitIDs && (
              <details className="text-sm">
                <summary className="cursor-pointer">Selected eval IDs</summary>
                <ul className="list-disc space-y-1 pl-5 [overflow-wrap:anywhere]">
                  {explicitIDs.map((id) => <li key={id}>{id}</li>)}
                </ul>
              </details>
            )}
            <div className="flex flex-wrap gap-2">
              {!fingerprint && result?.fingerprint && (
                <Button variant="secondary" size="sm" onClick={() => activate({ fingerprint: result.fingerprint })}>
                  Discover evals by fingerprint
                </Button>
              )}
              {fingerprint && explicit && (
                <Button variant="secondary" size="sm" onClick={() => activate(explicit)}>
                  Return to explicit IDs
                </Button>
              )}
              <Button variant="secondary" size="sm" disabled={readState.loading} onClick={() => read(readState.selector)}>
                Refresh comparison
              </Button>
            </div>
            <p role="status" className="text-sm">
              {readState.loading ? "Loading comparison…" : result ? "Comparison loaded." : ""}
            </p>
            {readState.error && <Alert message={`Could not load comparison. ${readState.error}`} />}
          </div>
        )}
      </Card>

      {result && (
        <div aria-busy={readState.loading}>
          <EvalComparisonResults result={result} rows={rows} repoLabel={repoLabel} />
        </div>
      )}
      {(result || writeState) && (
        <Card>
          <h3 className="font-semibold">Owner-wide comparison weights</h3>
          <p role="status" className="mt-1 text-sm">
            {writeState?.status === "saving" ? "Saving weights…" : writeState?.status === "saved" ? "Weights saved." : ""}
          </p>
          {writeState?.status === "failed" && <Alert message={`Could not save weights. ${writeState.error}`} />}
          {result && (
            <form onSubmit={saveWeights} className="mt-2 space-y-3">
              <p className="text-sm text-muted" id="eval-weight-range">Enter weights from 0 to 100 in steps of 0.01. Saved weights apply to all your eval comparisons.</p>
              <fieldset aria-describedby="eval-weight-range">
                <legend className="sr-only">Edit comparison weights</legend>
                <div className="grid gap-3 sm:grid-cols-3">
                  {comparisonWeightFields.map(([name, label]) => (
                    <label className="space-y-1 text-sm" key={name}>
                      <span className="block">{label} weight</span>
                      <input
                        key={result.composite.weights[name]}
                        className="w-full rounded-md border border-edge bg-surface px-2 py-1.5 text-fg"
                        type="number"
                        readOnly={weightsBusy}
                        min="0"
                        max="100"
                        step="0.01"
                        required
                        name={name}
                        defaultValue={result.composite.weights[name]}
                      />
                    </label>
                  ))}
                </div>
                <Button className="mt-3 aria-disabled:cursor-not-allowed aria-disabled:opacity-50" type="submit" aria-disabled={weightsBusy}>
                  Save weights
                </Button>
              </fieldset>
            </form>
          )}
        </Card>
      )}
    </section>
  );
}
