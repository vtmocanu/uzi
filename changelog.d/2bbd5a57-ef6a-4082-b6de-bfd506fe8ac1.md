### Changed

- **A `uza_` CLI token can make the owner's own eval writes (#5185).**
  Extending an eval, saving comparison weights, attaching or verifying a holdout, and configuring a repository's eval publication policy now accept your `uza_` token like a `uzc_` token; another user's eval or repository still answers 404.
