### Fixed

- **Forgejo autopilot reads the full label history when MAX_RESPONSE_ITEMS is lowered.**
  The issue-timeline read now pages until an empty page instead of stopping at the first page shorter than 50 entries.
