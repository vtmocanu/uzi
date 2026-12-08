// /evals/new (PRD #4814): a placeholder until the create and confirm flow (M2) lands here.

import { Link } from "react-router-dom";
import { PageHeader } from "../components/ui";

export function EvalNew() {
  return (
    <div className="space-y-6">
      <PageHeader title="Create eval" backTo="/evals" backLabel="Evals" />
      <div className="max-w-prose space-y-3 rounded-xl border border-dashed border-edge p-6 text-sm text-muted">
        <p>Creating an eval from the web is coming soon.</p>
        <p>
          Until then, create one with <code className="rounded bg-raised px-1.5 py-0.5 font-mono text-fg">uzi eval create</code>.
          It appears in your eval list as a draft.
        </p>
        <Link to="/evals" className="inline-block font-medium text-brand underline-offset-2 hover:underline">
          Back to Evals
        </Link>
      </div>
    </div>
  );
}
