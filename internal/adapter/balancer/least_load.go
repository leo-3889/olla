package balancer

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
)

// LeastLoadSelector places NEW conversations. An endpoint is busy when it holds
// as many requests as its limit (busy_queue_depth), and:
//
//  1. the highest priority that still has an endpoint that is not busy serves;
//  2. among those, the least busy one wins, ties rotate (SWRR);
//  3. with every endpoint busy, the least busy one overall wins, whatever its
//     priority; ties go to the higher priority.
//
// So a full endpoint overflows to its peers first and to lower priorities next.
// Least busy means the smallest share of its limit in use: 3 of 4 is busier
// than 4 of 8.
//
// Sticky sessions run first: a pinned conversation returns to its endpoint, busy
// or not, before Select is reached. This selector only sees sticky misses and
// failover attempts (retry.go calls Select again per attempt).
//
// With no tracker (load_probe off) nothing is measured and it behaves exactly
// like PrioritySelector.
type LeastLoadSelector struct {
	tracker domain.LoadTracker
	inner   *PrioritySelector

	// pending holds, per endpoint, the requests handed out by Select that the
	// tracker cannot see yet: they count from IncrementConnections on, which the
	// proxy calls right after Select. Without them the parallel requests of one
	// client would all see the same load and pick the same endpoint. The value is
	// when the entry lapses, in case an attempt never gets that far.
	pending map[string][]time.Time
	mu      sync.Mutex
}

// pendingTTL is how long an attempt that never opens holds its place.
const pendingTTL = time.Second

// NewLeastLoadSelector builds the selector. A nil tracker behaves like
// PrioritySelector.
func NewLeastLoadSelector(statsCollector ports.StatsCollector, tracker domain.LoadTracker) *LeastLoadSelector {
	return &LeastLoadSelector{
		inner:   NewPrioritySelector(statsCollector),
		tracker: tracker,
		pending: make(map[string][]time.Time),
	}
}

// Name returns the selection strategy name.
func (l *LeastLoadSelector) Name() string { return DefaultBalancerLeastLoad }

// candidate is a routable endpoint with its load resolved.
type candidate struct {
	endpoint *domain.Endpoint
	load     int
	limit    int
}

func (c candidate) busy() bool {
	// StatusBusy covers what the load does not show: a health reply so slow that
	// the engine must be struggling.
	return c.endpoint.Status == domain.StatusBusy || domain.AtLimit(c.load, c.limit)
}

// compare orders by the share of the limit in use, without dividing. An
// endpoint that is never busy is compared as if it had the default limit.
func (c candidate) compare(o candidate) int {
	limit := func(n int) int {
		if n <= 0 {
			return config.DefaultBusyQueueDepth
		}
		return n
	}
	return c.load*limit(o.limit) - o.load*limit(c.limit)
}

// Select applies the rules in the type comment.
func (l *LeastLoadSelector) Select(ctx context.Context, endpoints []*domain.Endpoint) (*domain.Endpoint, error) {
	if l.tracker == nil {
		return l.inner.Select(ctx, endpoints)
	}
	// Error texts byte-match PrioritySelector: switching load_balancer must not
	// change the failure an operator sees for the same empty fleet.
	if len(endpoints) == 0 {
		return nil, errors.New("no endpoints available")
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()

	var free, all []candidate
	for _, ep := range endpoints {
		if !ep.Status.IsRoutable() {
			continue
		}
		c := candidate{endpoint: ep, load: l.tracker.Load(ep) + l.pendingLocked(ep.URLString, now), limit: l.tracker.Limit(ep)}
		all = append(all, c)
		switch {
		case c.busy() || (len(free) > 0 && ep.Priority < free[0].endpoint.Priority):
		case len(free) > 0 && ep.Priority > free[0].endpoint.Priority:
			free = append(free[:0], c)
		default:
			free = append(free, c)
		}
	}
	if len(all) == 0 {
		return nil, errors.New("no routable endpoints available")
	}
	if len(free) == 0 {
		free = all
	}

	winner := l.inner.weightedRoundRobin(leastBusy(free))
	l.pending[winner.URLString] = append(l.pending[winner.URLString], now.Add(pendingTTL))
	return winner, nil
}

// leastBusy returns the endpoints tied for the lowest load, highest priority only.
func leastBusy(cands []candidate) []*domain.Endpoint {
	best := cands[0]
	tied := make([]*domain.Endpoint, 0, len(cands))
	for _, c := range cands {
		order := c.compare(best)
		if order == 0 {
			order = best.endpoint.Priority - c.endpoint.Priority
		}
		switch {
		case order < 0:
			best, tied = c, append(tied[:0], c.endpoint)
		case order == 0:
			tied = append(tied, c.endpoint)
		}
	}
	return tied
}

// pendingLocked drops the lapsed entries of url and counts the rest. Callers
// hold mu.
func (l *LeastLoadSelector) pendingLocked(url string, now time.Time) int {
	entries := l.pending[url]
	for len(entries) > 0 && !entries[0].After(now) {
		entries = entries[1:]
	}
	if len(entries) == 0 {
		delete(l.pending, url)
		return 0
	}
	l.pending[url] = entries
	return len(entries)
}

// IncrementConnections counts the attempt as open and settles one pending entry
// in its place. A sticky hit has no entry of its own and may settle another
// request's; that one is counted microseconds later, by its own increment.
func (l *LeastLoadSelector) IncrementConnections(endpoint *domain.Endpoint) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if entries := l.pending[endpoint.URLString]; len(entries) > 1 {
		l.pending[endpoint.URLString] = entries[1:]
	} else {
		delete(l.pending, endpoint.URLString)
	}
	l.inner.IncrementConnections(endpoint)
}

// DecrementConnections counts the attempt as finished.
func (l *LeastLoadSelector) DecrementConnections(endpoint *domain.Endpoint) {
	l.inner.DecrementConnections(endpoint)
}
