package loadprobe

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/thushan/olla/internal/core/domain"
)

type fakeOwn struct{ n atomic.Int64 }

func (f *fakeOwn) GetConnectionCount(string) int64 { return f.n.Load() }

// fakeEngine answers /health with total, or 500 while down.
type fakeEngine struct {
	*httptest.Server
	total atomic.Int64
	down  atomic.Bool
}

func newFakeEngine(t *testing.T) *fakeEngine {
	t.Helper()
	e := &fakeEngine{}
	e.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if e.down.Load() || r.URL.Path != "/health" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		fmt.Fprintf(w, `{"in_flight":%d}`, e.total.Load())
	}))
	t.Cleanup(e.Close)
	return e
}

func TestTracker_LoadIsOwnPlusOthers(t *testing.T) {
	engine, own := newFakeEngine(t), &fakeOwn{}
	limit := 4
	ep := &domain.Endpoint{URLString: engine.URL, Status: domain.StatusHealthy, BusyQueueDepth: &limit}
	tr := NewTracker(testConfig(), 8, own)
	want := func(when string, load int, busy bool) {
		t.Helper()
		if got := tr.Load(ep); got != load || tr.Busy(ep) != busy {
			t.Fatalf("%s: load %d busy %v, want %d %v", when, got, tr.Busy(ep), load, busy)
		}
	}

	own.n.Store(3)
	want("before the first poll", 3, false)

	engine.total.Store(3)
	tr.poll(t.Context(), []*domain.Endpoint{ep})
	want("the engine sees only our requests", 3, false)

	own.n.Store(4)
	want("a new request counts without a poll", 4, true)
	own.n.Store(2)
	want("so does a finished one", 2, false)

	engine.total.Store(5) // our 2 and 3 from other clients
	tr.poll(t.Context(), []*domain.Endpoint{ep})
	want("other clients", 5, true)
	own.n.Store(0)
	want("others remain when ours end", 3, false)

	engine.total.Store(0)
	tr.poll(t.Context(), []*domain.Endpoint{ep})
	want("others gone", 0, false)
}

// An engine that stops answering is probably busier, not idle. Its last reading
// stands for a while, but not for ever.
func TestTracker_KeepsLastReadingWhileEngineIsSilent(t *testing.T) {
	engine, own := newFakeEngine(t), &fakeOwn{}
	ep := &domain.Endpoint{URLString: engine.URL, Status: domain.StatusHealthy}
	tr := NewTracker(testConfig(), 8, own)
	now := time.Now()
	tr.now = func() time.Time { return now }

	engine.total.Store(6)
	tr.poll(t.Context(), []*domain.Endpoint{ep})
	engine.down.Store(true)
	now = now.Add(2*time.Minute - time.Second)
	tr.poll(t.Context(), []*domain.Endpoint{ep})
	if got := tr.Load(ep); got != 6 {
		t.Fatalf("load = %d while the engine is silent, want the last 6", got)
	}
	now = now.Add(2 * time.Second)
	own.n.Store(1)
	if got := tr.Load(ep); got != 1 {
		t.Fatalf("load = %d after the reading expired, want our own 1", got)
	}
}

// A request of ours that opens while the engine is being read is in its total, so
// it must not be taken for one of another client.
func TestTracker_OwnRequestOpenedDuringRead(t *testing.T) {
	own := &fakeOwn{}
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		own.n.Add(1)
		fmt.Fprint(w, `{"in_flight":5}`)
	}))
	defer engine.Close()
	ep := &domain.Endpoint{URLString: engine.URL, Status: domain.StatusHealthy}
	tr := NewTracker(testConfig(), 8, own)
	tr.poll(t.Context(), []*domain.Endpoint{ep})
	if got := tr.Load(ep); got != 5 {
		t.Fatalf("load = %d, want the 5 the engine reported", got)
	}
}

func TestTracker_ForgetsEndpointThatWentDown(t *testing.T) {
	engine := newFakeEngine(t)
	ep := &domain.Endpoint{URLString: engine.URL, Status: domain.StatusHealthy}
	tr := NewTracker(testConfig(), 8, &fakeOwn{})
	engine.total.Store(6)
	tr.poll(t.Context(), []*domain.Endpoint{ep})

	ep.Status = domain.StatusOffline
	tr.poll(t.Context(), []*domain.Endpoint{ep})
	if got := tr.Load(ep); got != 0 {
		t.Fatalf("load = %d for an endpoint that restarted, want 0", got)
	}
}

func TestTracker_Limits(t *testing.T) {
	zero, two := 0, 2
	own := &fakeOwn{}
	own.n.Store(5)
	tr := NewTracker(testConfig(), 5, own)
	for _, tc := range []struct {
		name  string
		limit *int
		busy  bool
	}{{"fleet default", nil, true}, {"own limit", &two, true}, {"0 is never busy", &zero, false}} {
		if got := tr.Busy(&domain.Endpoint{BusyQueueDepth: tc.limit}); got != tc.busy {
			t.Errorf("%s: busy = %v, want %v", tc.name, got, tc.busy)
		}
	}
	if NewTracker(testConfig(), 0, own).Busy(&domain.Endpoint{}) {
		t.Error("fleet default 0 must never be busy")
	}
}

func TestTracker_StartPollsAndStopEnds(t *testing.T) {
	engine := newFakeEngine(t)
	engine.total.Store(9)
	ep := &domain.Endpoint{URLString: engine.URL, Status: domain.StatusHealthy}
	cfg := testConfig()
	cfg.Interval = 10 * time.Millisecond
	tr := NewTracker(cfg, 8, &fakeOwn{})
	var polls atomic.Int32
	tr.Start(func(context.Context) ([]*domain.Endpoint, error) {
		polls.Add(1)
		return []*domain.Endpoint{ep}, nil
	})
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				tr.Stop()
				t.Fatalf("%s after %d polls", what, polls.Load())
			}
		}
	}
	waitFor("not busy", func() bool { return tr.Busy(ep) && polls.Load() > 5 })
	engine.total.Store(0)
	waitFor("still busy", func() bool { return !tr.Busy(ep) })
	tr.Stop()
	n := polls.Load()
	time.Sleep(40 * time.Millisecond)
	if polls.Load() != n {
		t.Fatal("polling went on after Stop")
	}
}
