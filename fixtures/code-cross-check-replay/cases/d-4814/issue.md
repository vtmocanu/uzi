# Evals tab: compare runs and show report evidence in the web UI

The web UI has no place to read an eval's report or compare evals. Extend the existing Evals tab: add a comparison panel and its results to the Evals list, and show the report evidence for each candidate on the eval detail view: pass counts, trial outcomes, publications and the CI checks observed on each published change.

The report view must keep refreshing while any publication or CI evidence is still expected, and stop refreshing once the report is final. Mirror the API's report types in the web client, add mock data for the mock build, cover the view with unit and browser tests, and update the user guide and the PRD.
