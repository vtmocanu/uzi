package store

// The sqlc-generated Capacity statement texts (issue #4731) the text-shape tests compare, so
// they measure exactly the SQL the app sends. Compiled only into this package's test binary.
var (
	AnalyticsOwnerCapacitySQL        = analyticsOwnerCapacity
	AnalyticsAllCapacitySQL          = analyticsAllCapacity
	AnalyticsOwnerAnthropicGaugesSQL = analyticsOwnerAnthropicGauges
	AnalyticsAllAnthropicGaugesSQL   = analyticsAllAnthropicGauges
	AnalyticsOwnerCodexGaugesSQL     = analyticsOwnerCodexGauges
	AnalyticsAllCodexGaugesSQL       = analyticsAllCodexGauges
	AnalyticsOwnerCapacitySlotsSQL   = analyticsOwnerCapacitySlots
	AnalyticsAllCapacitySlotsSQL     = analyticsAllCapacitySlots
	// Issue #4894: the recorded provider usage-limit history pairs.
	AnalyticsOwnerAnthropicHeadroomSQL = analyticsOwnerAnthropicHeadroom
	AnalyticsAllAnthropicHeadroomSQL   = analyticsAllAnthropicHeadroom
	AnalyticsOwnerCodexHeadroomSQL     = analyticsOwnerCodexHeadroom
	AnalyticsAllCodexHeadroomSQL       = analyticsAllCodexHeadroom
	ListRateLimitsForUserSQL           = listRateLimitsForUser
	GetCodexAccountRateLimitsOwnerSQL  = getCodexAccountRateLimitsForUser
	ListCodexAccountRateLimitsAdminSQL = listCodexAccountRateLimits
)
