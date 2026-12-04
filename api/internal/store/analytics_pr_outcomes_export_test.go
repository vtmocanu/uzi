package store

// The sqlc-generated PR outcomes statement texts (issue #4892) the drift test compares, so it
// measures exactly the SQL the app sends. Compiled only into this package's test binary.
var (
	AnalyticsOwnerPROutcomesSQL = analyticsOwnerPROutcomes
	AnalyticsAllPROutcomesSQL   = analyticsAllPROutcomes
)
