### Fixed

- **Usage folds retry a run cut short by a busy materializer (#4778).**
  A single run whose fold never got the materializer (it was still waiting behind a kick when its lane ended), or got it with less than half its lane budget left and then ran out of time, is retried on the next sweeper tick instead of being dropped or skipped for ten minutes. A run that had at least half its budget and still timed out is skipped as before.
