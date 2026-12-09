### Changed

- **Plan cross-check checkers now see the lead's issue-comment snapshot (#3168).**
  Both checker families receive the creation-time, bot-filtered snapshot as fenced untrusted data, `not supplied` when absent, isolated or over the envelope limit; comments never waive an issue or PRD requirement, change the safety defect rule, or count as owner steering, and code-stage checkers are unchanged.
