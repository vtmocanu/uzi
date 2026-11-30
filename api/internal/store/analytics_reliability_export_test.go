package store

// The sqlc-generated Reliability and latest-failure statement texts (issue #4685) and the
// supporting-failures statement texts (issue #4898), which the drift and generic-plan tests read
// verbatim so they check exactly the SQL the app sends. Compiled only into this package's test binary.
var (
	AnalyticsOwnerReliabilitySQL        = analyticsOwnerReliability
	AnalyticsAllReliabilitySQL          = analyticsAllReliability
	AnalyticsOwnerLatestFailureSQL      = analyticsOwnerLatestFailure
	AnalyticsAllLatestFailureSQL        = analyticsAllLatestFailure
	AnalyticsOwnerSupportingFailuresSQL = analyticsOwnerSupportingFailures
	AnalyticsAllSupportingFailuresSQL   = analyticsAllSupportingFailures
)
