//go:build analyticsevidence

package store

// Issue #4921: the request-path statement texts the analytics evidence harness's plan-only probe
// and dependency check read verbatim, so they check exactly the SQL the app sends. Compiled only
// into this package's test binary and only with -tags analyticsevidence. The Reliability and
// supporting-failures texts are exported by analytics_reliability_export_test.go, which stays
// untouched so a historical base tree can compile the evidence overlay.
var (
	AnalyticsTimezoneNamesSQL       = analyticsTimezoneNames
	AnalyticsUserExistsSQL          = analyticsUserExists
	AnalyticsRepoExistsSQL          = analyticsRepoExists
	AnalyticsOwnerRepoAccessibleSQL = analyticsOwnerRepoAccessible
	AnalyticsOwnerHistoryStartSQL   = analyticsOwnerHistoryStart
	AnalyticsAllHistoryStartSQL     = analyticsAllHistoryStart
)
