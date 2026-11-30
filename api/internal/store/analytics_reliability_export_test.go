package store

// The sqlc-generated Reliability, latest-failure and (issue #4898) supporting-failures statement
// texts (issue #4685) the generic-plan test PREPAREs verbatim and the drift tests compare, so
// both measure exactly the SQL the app sends. Compiled only into this package's test binary.
var (
	AnalyticsOwnerReliabilitySQL        = analyticsOwnerReliability
	AnalyticsAllReliabilitySQL          = analyticsAllReliability
	AnalyticsOwnerLatestFailureSQL      = analyticsOwnerLatestFailure
	AnalyticsAllLatestFailureSQL        = analyticsAllLatestFailure
	AnalyticsOwnerSupportingFailuresSQL = analyticsOwnerSupportingFailures
	AnalyticsAllSupportingFailuresSQL   = analyticsAllSupportingFailures
)
