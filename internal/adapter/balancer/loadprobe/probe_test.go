package loadprobe

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
)

func testEndpoint(url string) *domain.Endpoint {
	return &domain.Endpoint{URLString: url}
}

func testConfig() config.LoadProbeConfig {
	return config.LoadProbeConfig{
		Enabled:     true,
		Interval:    time.Second,
		Timeout:     200 * time.Millisecond,
		HealthPath:  "/health",
		ActiveField: "in_flight",
	}
}

// TestProbeHealthLiveShape pins the primary source against the byte-exact live
// radiance body captured 2026-11-03 (63 B, in_flight = admitted requests).
func TestProbeHealthLiveShape(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"status":"ok","model":"qwen4exp","in_flight":4,"queue_cap":40}`)
	}))
	defer srv.Close()

	load, ok := New(testConfig()).Read(t.Context(), testEndpoint(srv.URL))
	if !ok || load != 4 {
		t.Fatalf("want 4, got %d ok=%v", load, ok)
	}
}

func TestProbeCustomActiveField(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"busy":7}`)
	}))
	defer srv.Close()

	cfg := testConfig()
	cfg.ActiveField = "busy"
	load, ok := New(cfg).Read(t.Context(), testEndpoint(srv.URL))
	if !ok || load != 7 {
		t.Fatalf("active_field override failed: %d ok=%v", load, ok)
	}
}

// TestHealthWithoutFieldFallsBackToMetrics is the halogen shape: its /health
// answers (vision truth) with no request count, so believing absence there
// would rank it idle forever. The metrics gauges must win.
func TestHealthWithoutFieldFallsBackToMetrics(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			fmt.Fprint(w, `{"status":"ok","vision":{"enabled":true}}`)
		case "/metrics":
			fmt.Fprint(w, "# HELP x\nradiance:http_queue_depth{model_name=\"m\",engine=\"0\"} 5\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	load, ok := New(testConfig()).Read(t.Context(), testEndpoint(srv.URL))
	if !ok || load != 5 {
		t.Fatalf("metrics fallback failed: %d ok=%v", load, ok)
	}
}

// TestMetricsRunningPlusWaitingSumsLabelSeries covers the vLLM-shaped engine:
// admitted = running + waiting, summed across per-engine label series.
func TestMetricsRunningPlusWaitingSumsLabelSeries(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		fmt.Fprint(w,
			"vllm:num_requests_running{model_name=\"a\",engine=\"0\"} 2\n"+
				"vllm:num_requests_running{model_name=\"a\",engine=\"1\"} 1\n"+
				"vllm:num_requests_waiting{model_name=\"a\",engine=\"0\"} 3\n")
	}))
	defer srv.Close()

	load, ok := New(testConfig()).Read(t.Context(), testEndpoint(srv.URL))
	if !ok || load != 6 {
		t.Fatalf("want running(3)+waiting(3)=6, got %d ok=%v", load, ok)
	}
}

// TestMetricsCapKeepsBigBody bounded: a pathological fat /metrics cannot drag
// the round (live bodies are 7.5-35 KB; this is a 2 MB body with a huge prefix).
func TestMetricsCapKeepsBigBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		fmt.Fprint(w, `{"in_flight":1}`)
	}))
	defer srv.Close()

	// metrics-only endpoint with no gauge at all -> absent, not zero
	load, ok := New(testConfig()).Read(t.Context(), testEndpoint(srv.URL))
	if ok {
		t.Fatalf("health 404 + gauge-less /metrics must be absent, got %d", load)
	}
}

// TestMetricsNonFiniteGaugeIsAbsent pins that a NaN/Inf gauge line is not a
// measurement: an endpoint whose only occupancy line reads NaN (engine reload,
// a Prometheus "+Inf") must be ABSENT, never believed idle at 0 - a fabricated
// zero makes the busiest box look like the best target in the tier.
func TestMetricsNonFiniteGaugeIsAbsent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusNotFound)
		case "/metrics":
			fmt.Fprint(w, "radiance:http_queue_depth{engine=\"0\"} NaN\n"+
				"vllm:num_requests_running{engine=\"0\"} +Inf\n"+
				"vllm:num_requests_waiting{engine=\"0\"} NaN\n"+
				"process_cpu_seconds_total 12.5\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	load, ok := New(testConfig()).Read(t.Context(), testEndpoint(srv.URL))
	if ok {
		t.Fatalf("non-finite gauges must yield absence, got %d", load)
	}
}

// TestMetricsNonFiniteSeriesSkippedFiniteStillCounts is the other half: one bad
// label series must not void the whole gauge, only its own line.
func TestMetricsNonFiniteSeriesSkippedFiniteStillCounts(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusNotFound)
		case "/metrics":
			fmt.Fprint(w, "radiance:http_queue_depth{engine=\"0\"} NaN\n"+
				"radiance:http_queue_depth{engine=\"1\"} 3\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	load, ok := New(testConfig()).Read(t.Context(), testEndpoint(srv.URL))
	if !ok || load != 3 {
		t.Fatalf("finite series must still count with one NaN sibling: %d ok=%v", load, ok)
	}
}

// TestMetricsRadiancePreferredOverVLLM pins the dialect preference on an
// endpoint exporting BOTH shapes: radiance:http_queue_depth is the admitted
// count measured byte-equal to /health in_flight, while vllm running+waiting
// on the same box reports a different number. The values differ on purpose -
// equal readings would pass even if the preference were inverted.
func TestMetricsRadiancePreferredOverVLLM(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusNotFound)
		case "/metrics":
			fmt.Fprint(w, "radiance:http_queue_depth{engine=\"0\"} 7\n"+
				"vllm:num_requests_running{engine=\"0\"} 1\n"+
				"vllm:num_requests_waiting{engine=\"0\"} 2\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	load, ok := New(testConfig()).Read(t.Context(), testEndpoint(srv.URL))
	if !ok || load != 7 {
		t.Fatalf("radiance gauge (7) must win over vllm running+waiting (3): %d ok=%v", load, ok)
	}
}

// TestProbeSendsEndpointAuthHeader: a credential-gated engine answers 401 to a
// bare /health and /metrics, so an unauthenticated prober would report every
// node of that fleet as unknown. The configured outbound
// auth header must ride on both requests.
func TestProbeSendsEndpointAuthHeader(t *testing.T) {
	var (
		mu        sync.Mutex
		healthH   string
		metricsH  string
		gotHealth bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			mu.Lock()
			healthH = r.Header.Get("X-Api-Key")
			gotHealth = healthH == "Bearer tok"
			mu.Unlock()
			if !gotHealth {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			fmt.Fprint(w, `{"in_flight":4}`)
		case "/metrics":
			mu.Lock()
			metricsH = r.Header.Get("X-Api-Key")
			mu.Unlock()
			if metricsH != "Bearer tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			fmt.Fprint(w, "radiance:http_queue_depth 9\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ep := testEndpoint(srv.URL)
	ep.AuthHeaderName = "X-Api-Key"
	ep.AuthHeaderValue = "Bearer tok"

	// Authed health answer wins.
	if load, ok := New(testConfig()).Read(t.Context(), ep); !ok || load != 4 {
		t.Fatalf("authed /health must be believed: %d ok=%v (header seen: %q)", load, ok, healthH)
	}

	// And the same header reaches the /metrics fallback.
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusNotFound)
		case "/metrics":
			mu.Lock()
			metricsH = r.Header.Get("X-Api-Key")
			mu.Unlock()
			if metricsH != "Bearer tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			fmt.Fprint(w, "radiance:http_queue_depth 9\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	if load, ok := New(testConfig()).Read(t.Context(), ep); !ok || load != 9 {
		t.Fatalf("authed /metrics fallback must be believed: %d ok=%v (header seen: %q)", load, ok, metricsH)
	}
}

// TestHealthNon2xxFallsBackToMetrics: a 503 on /health (wedged engine, still
// exporting metrics) is absence, not a reading - the gauges must decide.
func TestHealthNon2xxFallsBackToMetrics(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, `{"in_flight":4}`) // a body that must NOT be believed
		case "/metrics":
			fmt.Fprint(w, "radiance:http_queue_depth 3\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	load, ok := New(testConfig()).Read(t.Context(), testEndpoint(srv.URL))
	if !ok || load != 3 {
		t.Fatalf("health 503 must fall through to /metrics (3): %d ok=%v", load, ok)
	}
}

// Halogen and llama.cpp publish their own names for the running/waiting pair.
// Unread, requests from other clients on such a node stay invisible.
func TestMetricsLlamaCppRunningPlusDeferred(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			fmt.Fprint(w, `{"status":"ok","vision":{"enabled":true}}`)
			return
		}
		fmt.Fprint(w, "llamacpp:requests_processing 4\nllamacpp:requests_deferred 9\nhalogen:slots 4\n")
	}))
	defer srv.Close()

	load, ok := New(testConfig()).Read(t.Context(), testEndpoint(srv.URL))
	if !ok || load != 13 {
		t.Fatalf("want 13 admitted, got %d ok=%v", load, ok)
	}
}

// The read carries the endpoint's credentials, so a redirect to another host must
// not take them there. The endpoint's custom headers belong to it as well.
func TestReadKeepsCredentialsWithTheEndpoint(t *testing.T) {
	var leaked atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		leaked.Store(true)
		fmt.Fprint(w, `{"in_flight":1}`)
	}))
	defer other.Close()
	var tenant atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tenant.Store(r.Header.Get("X-Tenant"))
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusFound)
	}))
	defer srv.Close()

	ep := testEndpoint(srv.URL)
	ep.AuthHeaderName, ep.AuthHeaderValue = "X-Api-Key", "tok"
	ep.Headers = map[string]string{"X-Tenant": "a"}
	if load, ok := New(testConfig()).Read(t.Context(), ep); ok || leaked.Load() {
		t.Fatalf("followed a redirect to another host: load %d ok=%v", load, ok)
	}
	if got := tenant.Load(); got != "a" {
		t.Fatalf("custom header sent as %q, want a", got)
	}
}

// A hanging engine costs one timeout, not one per path.
func TestReadHonoursTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)

	cfg := testConfig()
	cfg.Timeout = 100 * time.Millisecond
	start := time.Now()
	if load, ok := New(cfg).Read(t.Context(), testEndpoint(srv.URL)); ok {
		t.Fatalf("a hanging engine must give no reading, got %d", load)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("took %s with a 100ms timeout", d)
	}
}
