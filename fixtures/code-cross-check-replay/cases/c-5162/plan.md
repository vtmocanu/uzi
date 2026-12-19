Synthetic plan (reconstructed for the replay corpus; not the historically approved plan)

1. Client: add a typed unresolved-terminal error and refusal codes, and expose the acknowledgement evidence the runner needs.
2. Client: add an optional dispatch guard that runs synchronously right before every transport call of a state report, including transient retries, strict-decode resends and deferred dispatches, and thread it through the park and hold methods.
3. Outbox: record a process-local unjournaled selection under the run lock so a competing install for the same run and generation defers.
4. Terminal resolve: classify the answer to an unjournaled terminal send and return a typed unresolved result for any refusal.
5. Runner: latch the flight unresolved on a refusal; check the latch at the report entry and pass a guard that re-checks it to the client for every state report dispatch.
6. Runner: skip finalize retirement and custody settle behind the latch, retain the clone at the first retention site, and re-check the latch after the awaits in the non-guarded custody settle.
7. Tests for every guarded site, the retry window and the custody exits; ADR-1393 amendment and a changelog fragment.
