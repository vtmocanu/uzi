Synthetic plan (reconstructed for the replay corpus; not the historically approved plan)

1. API: attach an optional outer lead_kind field set to self_improve on plan-stage checker claims whose lead run is a self-improvement run, outside the candidate digest and only when the claim still fits the envelope limit; refuse it on code claims.
2. Worker protocol and decoders: accept the field only as self_improve on plan claims and strip it from the candidate data the model reads.
3. Both plan checker families: when the field is present, add one rule line to the shared plan brief before the scratch-placement fact.
4. Tests: claim response and bounds tests, a live-database test, decoder tests and sha256 pins proving the ordinary briefs are unchanged.
5. Docs: a self-improvement candidate-lists part of the cross-check user guide (delivery, the rule, what stays unchanged, mixed versions, known limits) with its embedded mirror, an ADR-2149 amendment, ARCHITECTURE and the spec line, and a changelog fragment.
