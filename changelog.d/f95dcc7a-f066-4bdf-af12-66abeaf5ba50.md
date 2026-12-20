### Fixed

- **An older worker can no longer claim a fresh-context planning-wall resume and set its checkpoint aside (#5207).**
  A claim that starts the fresh conversation now requires a worker advertising `planning_wall_fresh_v1`, so an older worker leaves the run queued with its claim generation and custody unchanged, and run health can report the wait when no eligible online worker advertises it; placement, ephemeral provisioning and hibernation wake are unchanged, and a busy older hosted worker holding such a run does not roll on its own.
