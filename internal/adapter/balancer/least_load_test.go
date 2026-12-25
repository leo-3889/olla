package balancer

import (
	"sync"
	"testing"
	"time"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
)

// stubTracker answers canned loads. Requests the test opens through the selector
// are added when stats is set, as the real tracker does.
type stubTracker struct {
	loads  map[string]int
	limits map[string]int
	stats  ports.StatsCollector
}

func (s *stubTracker) Load(ep *domain.Endpoint) int {
	load := s.loads[ep.Name]
	if s.stats != nil {
		load += int(s.stats.GetConnectionCount(ep.URLString))
	}
	return load
}

func (s *stubTracker) Limit(ep *domain.Endpoint) int { return s.limits[ep.Name] }

func mustSelect(t *testing.T, s domain.EndpointSelector, eps ...*domain.Endpoint) *domain.Endpoint {
	t.Helper()
	got, err := s.Select(t.Context(), eps)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestLeastLoadSelector_RegisteredInFactory(t *testing.T) {
	factory := NewFactory(NewTestStatsCollector())

	selector, err := factory.Create(DefaultBalancerLeastLoad)
	if err != nil {
		t.Fatalf("factory must register %q: %v", DefaultBalancerLeastLoad, err)
	}
	if selector.Name() != DefaultBalancerLeastLoad {
		t.Errorf("Name() = %q, want %q", selector.Name(), DefaultBalancerLeastLoad)
	}

	found := false
	for _, s := range factory.GetAvailableStrategies() {
		if s == DefaultBalancerLeastLoad {
			found = true
		}
	}
	if !found {
		t.Error("GetAvailableStrategies must list least-load alongside the existing balancers")
	}

	for _, name := range []string{DefaultBalancerPriority, DefaultBalancerRoundRobin, DefaultBalancerLeastConnections} {
		if _, err := factory.Create(name); err != nil {
			t.Errorf("existing balancer %q broke: %v", name, err)
		}
	}
}

// TestLeastLoadSelector_ZeroSignalMatchesPriority is the byte-identical gate:
// with no tracker wired, least-load must reproduce the exact smooth weighted
// round-robin of the priority balancer.
func TestLeastLoadSelector_ZeroSignalMatchesPriority(t *testing.T) {
	ctx := t.Context()
	endpoints := []*domain.Endpoint{
		createPriorityEndpoint("a", 11434, domain.StatusHealthy, 100),
		createPriorityEndpoint("b", 11435, domain.StatusHealthy, 100),
	}

	priority := NewPrioritySelector(NewTestStatsCollector())
	leastLoad := NewLeastLoadSelector(NewTestStatsCollector(), nil)

	for i := range 6 {
		want, err := priority.Select(ctx, endpoints)
		if err != nil {
			t.Fatalf("priority select #%d: %v", i, err)
		}
		got, err := leastLoad.Select(ctx, endpoints)
		if err != nil {
			t.Fatalf("least-load select #%d: %v", i, err)
		}
		if got.URLString != want.URLString {
			t.Fatalf("select #%d: least-load chose %s, priority chose %s - the knob-off path must be identical",
				i, got.URLString, want.URLString)
		}
	}
}

// The three rules, one row per situation. Priorities: first 100, peer 100 when
// present, second 95, third 90.
func TestLeastLoadSelector_Rules(t *testing.T) {
	const absent = -1
	for _, tc := range []struct {
		name                       string
		first, peer, second, third int
		want                       string
	}{
		{"highest priority while it has room", 2, absent, 0, 0, "first"},
		{"one below the limit still has room", 3, absent, 0, 0, "first"},
		{"full: next priority", 4, absent, 0, 0, "second"},
		{"both full: the one after", 4, absent, 8, 1, "third"},
		{"all full: smallest share, any priority", 5, absent, 8, 4, "second"},
		{"all full at the same share: higher priority", 4, absent, 8, 3, "first"},
		{"the only node queues", 9, absent, absent, absent, "first"},
		{"peers: least busy", 3, 1, 0, 0, "peer"},
		{"peers: a full one overflows to its peer first", 4, 3, 0, 0, "peer"},
		{"peers all full: next priority", 4, 4, 0, 0, "second"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracker := &stubTracker{
				loads:  map[string]int{"first": tc.first, "peer": tc.peer, "second": tc.second, "third": tc.third},
				limits: map[string]int{"first": 4, "peer": 4, "second": 8, "third": 3},
			}
			var eps []*domain.Endpoint
			for i, n := range []struct {
				name string
				prio int
			}{{"third", 90}, {"second", 95}, {"peer", 100}, {"first", 100}} {
				if tracker.loads[n.name] != absent {
					eps = append(eps, createPriorityEndpoint(n.name, 11434+i, domain.StatusHealthy, n.prio))
				}
			}
			if got := mustSelect(t, NewLeastLoadSelector(NewTestStatsCollector(), tracker), eps...); got.Name != tc.want {
				t.Fatalf("picked %s, want %s", got.Name, tc.want)
			}
		})
	}
}

// Least busy is the share of the limit, not the raw count.
func TestLeastLoadSelector_ComparesShareOfLimit(t *testing.T) {
	small := createPriorityEndpoint("small", 11434, domain.StatusHealthy, 100)
	big := createPriorityEndpoint("big", 11435, domain.StatusHealthy, 100)
	tracker := &stubTracker{loads: map[string]int{"small": 3, "big": 4}, limits: map[string]int{"small": 4, "big": 8}}
	if got := mustSelect(t, NewLeastLoadSelector(NewTestStatsCollector(), tracker), small, big); got.Name != "big" {
		t.Fatalf("4 of 8 is less busy than 3 of 4, picked %s", got.Name)
	}

	// Limit 0 is never busy, and compares as if it had the default limit.
	tracker.limits["big"], tracker.loads["big"] = 0, 5
	if got := mustSelect(t, NewLeastLoadSelector(NewTestStatsCollector(), tracker), small, big); got.Name != "big" {
		t.Fatalf("5 of the default 8 is less busy than 3 of 4, picked %s", got.Name)
	}
	tracker.loads["big"] = 500
	if got := mustSelect(t, NewLeastLoadSelector(NewTestStatsCollector(), tracker), big); got.Name != "big" {
		t.Fatalf("picked %s", got.Name)
	}
}

// StatusBusy from a very slow health reply counts even with no load to show.
func TestLeastLoadSelector_SlowEndpointOverflows(t *testing.T) {
	slow := createPriorityEndpoint("slow", 11434, domain.StatusBusy, 100)
	next := createPriorityEndpoint("next", 11435, domain.StatusHealthy, 95)
	tracker := &stubTracker{limits: map[string]int{"slow": 4, "next": 4}}
	if got := mustSelect(t, NewLeastLoadSelector(NewTestStatsCollector(), tracker), slow, next); got.Name != "next" {
		t.Fatalf("picked %s, want next", got.Name)
	}
}

func TestLeastLoadSelector_LowerPriorityServesWhenHigherIsDown(t *testing.T) {
	down := createPriorityEndpoint("down", 11434, domain.StatusOffline, 100)
	low := createPriorityEndpoint("low", 11435, domain.StatusHealthy, 90)
	if got := mustSelect(t, NewLeastLoadSelector(NewTestStatsCollector(), &stubTracker{}), down, low); got.Name != "low" {
		t.Fatalf("picked %s, want low", got.Name)
	}
}

// Requests arriving together all select before any of them is open. They fill the
// first endpoint exactly, and a slot that frees up is used by the next one.
func TestLeastLoadSelector_BurstFillsThenOverflows(t *testing.T) {
	first := createPriorityEndpoint("first", 11434, domain.StatusHealthy, 100)
	second := createPriorityEndpoint("second", 11435, domain.StatusHealthy, 95)
	stats := NewTestStatsCollector()
	selector := NewLeastLoadSelector(stats, &stubTracker{stats: stats, limits: map[string]int{"first": 4, "second": 8}})

	var chosen []*domain.Endpoint
	counts := map[string]int{}
	for range 10 {
		got := mustSelect(t, selector, first, second)
		chosen = append(chosen, got)
		counts[got.Name]++
	}
	if counts["first"] != 4 || counts["second"] != 6 {
		t.Fatalf("10 at once: got %v, want 4 on first and 6 on second", counts)
	}
	for _, ep := range chosen {
		selector.IncrementConnections(ep)
	}
	if len(selector.pending) != 0 {
		t.Fatalf("opened requests must no longer be pending, got %v", selector.pending)
	}
	if got := mustSelect(t, selector, first, second); got.Name != "second" {
		t.Fatalf("first still holds 4: picked %s", got.Name)
	}
	selector.DecrementConnections(first)
	if got := mustSelect(t, selector, first, second); got.Name != "first" {
		t.Fatalf("first has a free slot: picked %s", got.Name)
	}
}

func TestLeastLoadSelector_ConcurrentBurstNeverExceedsLimit(t *testing.T) {
	first := createPriorityEndpoint("first", 11434, domain.StatusHealthy, 100)
	second := createPriorityEndpoint("second", 11435, domain.StatusHealthy, 95)
	stats := NewTestStatsCollector()
	selector := NewLeastLoadSelector(stats, &stubTracker{stats: stats, limits: map[string]int{"first": 12, "second": 100}})

	var wg sync.WaitGroup
	for range 60 {
		wg.Go(func() {
			got, err := selector.Select(t.Context(), []*domain.Endpoint{first, second})
			if err != nil {
				t.Error(err)
				return
			}
			selector.IncrementConnections(got)
		})
	}
	wg.Wait()
	if n := stats.GetConnectionCount(first.URLString); n != 12 {
		t.Fatalf("first holds %d of 12", n)
	}
}

// An attempt that never opens must not hold its place for ever.
func TestLeastLoadSelector_PendingLapses(t *testing.T) {
	first := createPriorityEndpoint("first", 11434, domain.StatusHealthy, 100)
	second := createPriorityEndpoint("second", 11435, domain.StatusHealthy, 95)
	selector := NewLeastLoadSelector(NewTestStatsCollector(), &stubTracker{limits: map[string]int{"first": 1, "second": 9}})
	selector.pending[first.URLString] = []time.Time{time.Now().Add(time.Hour)}
	if got := mustSelect(t, selector, first, second); got.Name != "second" {
		t.Fatalf("the pending request fills first: picked %s", got.Name)
	}
	selector.pending[first.URLString] = []time.Time{time.Now().Add(-time.Millisecond)}
	if got := mustSelect(t, selector, first, second); got.Name != "first" {
		t.Fatalf("the lapsed request still holds its place: picked %s", got.Name)
	}
}

// Opening one request settles one pending place, not those of the others.
func TestLeastLoadSelector_OpeningSettlesOnePending(t *testing.T) {
	first := createPriorityEndpoint("first", 11434, domain.StatusHealthy, 100)
	second := createPriorityEndpoint("second", 11435, domain.StatusHealthy, 95)
	stats := NewTestStatsCollector()
	selector := NewLeastLoadSelector(stats, &stubTracker{stats: stats, limits: map[string]int{"first": 2, "second": 9}})
	mustSelect(t, selector, first, second)
	mustSelect(t, selector, first, second)
	selector.IncrementConnections(first)
	if got := mustSelect(t, selector, first, second); got.Name != "second" {
		t.Fatalf("first holds one open and one pending request of 2: picked %s", got.Name)
	}
}

// Only new conversations overflow. One that started on a full endpoint returns
// to its cache there, and one that overflowed stays where it went.
func TestLeastLoadSelector_ConversationsStay(t *testing.T) {
	first := createPriorityEndpoint("first", 11434, domain.StatusHealthy, 100)
	second := createPriorityEndpoint("second", 11435, domain.StatusHealthy, 95)
	tracker := &stubTracker{loads: map[string]int{}, limits: map[string]int{"first": 4, "second": 8}}
	w := NewStickySessionWrapper(NewLeastLoadSelector(NewTestStatsCollector(), tracker),
		config.StickySessionConfig{Enabled: true, IdleTTLSeconds: 60, MaxSessions: 100})
	w.Start()
	defer w.Stop()
	turn := func(key, want string) {
		t.Helper()
		ctx, _ := injectKey(t.Context(), key, "session_header")
		got, err := w.Select(ctx, []*domain.Endpoint{first, second})
		if err != nil {
			t.Fatal(err)
		}
		if got.Name != want {
			t.Fatalf("%s went to %s, want %s", key, got.Name, want)
		}
	}

	turn("old", "first")
	tracker.loads["first"] = 4
	first.Status = domain.StatusBusy
	turn("old", "first")
	turn("new", "second")
	tracker.loads["first"] = 0
	first.Status = domain.StatusHealthy
	turn("new", "second")
}

func TestLeastLoadSelector_ErrorsMatchPriority(t *testing.T) {
	selector := NewLeastLoadSelector(NewTestStatsCollector(), &stubTracker{})
	if _, err := selector.Select(t.Context(), nil); err == nil {
		t.Fatal("empty candidate list must error")
	}
	offline := createPriorityEndpoint("off", 11434, domain.StatusOffline, 100)
	if _, err := selector.Select(t.Context(), []*domain.Endpoint{offline}); err == nil {
		t.Fatal("no-routable candidate list must error")
	}
}

// TestLeastLoadSelector_ErrorTextsByteMatchPriority: switching load_balancer
// must not change the error contract a caller or an operator sees for the same
// empty fleet, so the texts are asserted byte-for-byte against priority's.
func TestLeastLoadSelector_ErrorTextsByteMatchPriority(t *testing.T) {
	offline := createPriorityEndpoint("off", 11434, domain.StatusOffline, 100)
	cases := []struct {
		name      string
		endpoints []*domain.Endpoint
	}{
		{"empty", nil},
		{"none routable", []*domain.Endpoint{offline}},
	}
	for _, tc := range cases {
		_, wantErr := NewPrioritySelector(NewTestStatsCollector()).Select(t.Context(), tc.endpoints)
		_, gotErr := NewLeastLoadSelector(NewTestStatsCollector(), &stubTracker{}).Select(t.Context(), tc.endpoints)
		if wantErr == nil || gotErr == nil {
			t.Fatalf("%s: expected errors from both selectors", tc.name)
		}
		if gotErr.Error() != wantErr.Error() {
			t.Errorf("%s: least-load error %q must byte-match priority's %q", tc.name, gotErr, wantErr)
		}
	}
}
