### Fixed

- **Forgejo autopilot keeps reading label history past short pages when MAX_RESPONSE_ITEMS is lowered.**
  The issue-timeline read now pages until an empty page instead of stopping at the first page shorter than 50 entries. Forgejo releases without the upstream timeline pagination fix can still return an empty page mid-history, which ends the read early (tracked in #5000).
