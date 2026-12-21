### Fixed

- **Subagents are told up front which reads the guardrail denies.**
  Reviewers, auditors and other subagents now get the `/proc`, process-environment, process-table and credential-file denials in their worker safety rules, so they stop spending calls discovering them.
