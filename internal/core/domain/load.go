package domain

// LoadTracker is the one source for how loaded an endpoint is. The balancer
// and the Busy status both read it, so what an operator sees and where new
// conversations go cannot disagree.
type LoadTracker interface {
	// Load is the number of requests the endpoint is running or has queued.
	Load(endpoint *Endpoint) int
	// Limit is the load from which the endpoint is Busy (0 = never).
	Limit(endpoint *Endpoint) int
}

// AtLimit is the definition of Busy for a load and a limit.
func AtLimit(load, limit int) bool {
	return limit > 0 && load >= limit
}
