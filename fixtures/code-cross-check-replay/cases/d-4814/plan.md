Synthetic plan (reconstructed for the replay corpus; not the historically approved plan)

1. Add the eval report, comparison and publication types to the web API types and client, mirroring the Go report wire.
2. Add mock data and mock routes for evals, comparisons and reports.
3. Extend the Evals list with a comparison panel and results, and extend the eval detail view with the report evidence.
4. Add a report evidence component for candidate counts, trial outcomes, publications and CI checks on the live target, with a helper that decides when the report is settled so the view can stop polling.
5. Extend the snapshot hook to poll the report until it is settled.
6. Unit and browser tests for the tab, the view, the evidence component and the mocks.
7. Update the user guide, its embedded mirror, the spec line and the PRD, and add a changelog fragment.
