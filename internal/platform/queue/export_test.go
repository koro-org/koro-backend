package queue

// Test seams for the shortestPeriod cache (BE-080).
var (
	ShortestPeriod        = shortestPeriod
	ComputeShortestPeriod = computeShortestPeriod
)

// IsFailure is the worker's failure classification (BE-265: a deferral is none).
var IsFailure = isFailure
