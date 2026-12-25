package loadprobe

import (
	"context"
	"sync"
	"time"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
)

// othersMaxAge is how long the last reading stands while an engine does not
// answer. A long prefill can starve an engine's API for more than 100 s, which
// is when it is busiest. A package var so tests can shrink it.
var othersMaxAge = 2 * time.Minute

// connectionCounter reports the requests this gateway has open to an endpoint.
type connectionCounter interface {
	GetConnectionCount(endpointURL string) int64
}

type reading struct {
	at     time.Time
	others int
}

// Tracker knows how many requests each endpoint carries.
//
// The gateway's own requests are counted as they start and end, so that part is
// always current. Requests from other clients are only visible to the engine:
// every interval it is asked for its total, and whatever the gateway did not
// send is kept as "others". Freezing the engine's total between two polls
// instead would let a burst pile up on a node that filled in the meantime.
type Tracker struct {
	prober     *Prober
	own        connectionCounter
	readings   map[string]reading
	cancel     context.CancelFunc
	now        func() time.Time
	interval   time.Duration
	fleetLimit int
	wg         sync.WaitGroup
	mu         sync.RWMutex
}

var _ domain.LoadTracker = (*Tracker)(nil)

// NewTracker builds a Tracker. fleetLimit is proxy.busy_queue_depth, used by
// endpoints that do not set their own.
func NewTracker(cfg config.LoadProbeConfig, fleetLimit int, own connectionCounter) *Tracker {
	return &Tracker{
		prober: New(cfg), own: own, fleetLimit: fleetLimit, interval: cfg.Interval,
		readings: make(map[string]reading), now: time.Now,
	}
}

// Start polls the endpoints returned by list until Stop. The first poll runs
// at once.
func (t *Tracker) Start(list func(context.Context) ([]*domain.Endpoint, error)) {
	ctx, cancel := context.WithCancel(context.Background())
	t.cancel = cancel
	t.wg.Go(func() {
		ticker := time.NewTicker(t.interval)
		defer ticker.Stop()
		for {
			if endpoints, err := list(ctx); err == nil {
				t.poll(ctx, endpoints)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	})
}

// Stop ends polling and waits for the running poll.
func (t *Tracker) Stop() {
	if t.cancel != nil {
		t.cancel()
	}
	t.wg.Wait()
}

func (t *Tracker) poll(ctx context.Context, endpoints []*domain.Endpoint) {
	var wg sync.WaitGroup
	for _, ep := range endpoints {
		if !ep.Status.IsRoutable() {
			// Whatever was queued there is gone; do not hold it against the
			// endpoint when it returns.
			t.mu.Lock()
			delete(t.readings, ep.URLString)
			t.mu.Unlock()
			continue
		}
		wg.Go(func() { t.pollOne(ctx, ep) })
	}
	wg.Wait()
}

func (t *Tracker) pollOne(ctx context.Context, ep *domain.Endpoint) {
	before := t.own.GetConnectionCount(ep.URLString)
	total, ok := t.prober.Read(ctx, ep)
	if !ok {
		return
	}
	// Own requests that started or ended during the read may or may not be in
	// the total. Assume they are: a phantom would divert chats for an interval.
	own := max(before, t.own.GetConnectionCount(ep.URLString))

	t.mu.Lock()
	t.readings[ep.URLString] = reading{at: t.now(), others: max(0, total-int(own))}
	t.mu.Unlock()
}

// Load implements domain.LoadTracker.
func (t *Tracker) Load(ep *domain.Endpoint) int {
	t.mu.RLock()
	r := t.readings[ep.URLString]
	t.mu.RUnlock()

	load := int(t.own.GetConnectionCount(ep.URLString))
	if r.others > 0 && t.now().Sub(r.at) < othersMaxAge {
		load += r.others
	}
	return load
}

// Limit implements domain.LoadTracker.
func (t *Tracker) Limit(ep *domain.Endpoint) int {
	if ep.BusyQueueDepth != nil {
		return *ep.BusyQueueDepth
	}
	return t.fleetLimit
}

// Busy reports whether the endpoint is at its limit.
func (t *Tracker) Busy(ep *domain.Endpoint) bool {
	return domain.AtLimit(t.Load(ep), t.Limit(ep))
}
