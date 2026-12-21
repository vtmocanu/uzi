### Fixed

- **Subagents are told up front not to read `/proc`, the process environment or credentials.**
  Reviewers, auditors and other subagents now get that rule in their worker safety rules, so they stop spending calls on reads the guardrail refuses.
