# Plan cross-check: judge a self-improvement plan against its chosen candidate

A self-improvement run's issue body lists several candidate recommendations, and its plan chooses one. The plan checker judges coverage against the whole list, so every unchosen candidate is reported as a requirement gap.

Send a server-derived lead kind on plan checker claims for self-improvement runs, and, only for those claims, add a rule to the shared plan brief: coverage is judged against the chosen candidate, unchosen candidates are not itemised, and safety constraints on touched code stay errors. Ordinary plan and code briefs must stay byte-identical. Document the rule, its delivery limits, mixed-version behaviour and known limits in the user guide and the ADR.

Acceptance criterion: the user guide says which other constraints, stated only by an unchosen candidate, the candidate-list rule does not keep binding on code the plan touches, with a compatibility requirement as the example.
