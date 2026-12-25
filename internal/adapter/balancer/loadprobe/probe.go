// Package loadprobe tracks how many requests each engine endpoint is carrying.
//
// Nothing here reads InfluxDB. The numbers come from the engines themselves
// (measured 2026-11-03 on the live fleet: radiance answers /health in ~1.0 ms
// with a 63-byte body, also while 4 generations were mid-flight; /metrics is
// 34 KB in ~1.8 ms) and from the gateway's own open requests, so the routing
// path has no external dependency.
package loadprobe

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/thushan/olla/internal/adapter/factory"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
)

const (
	// maxHealthBytes caps the health-body read. The live shape is 63 bytes;
	// the cap only stops a pathological endpoint from stalling the poll.
	maxHealthBytes = 64 << 10
	// maxMetricsBytes caps the /metrics fallback read. Live bodies measure
	// 34-35 KB (radiance) and 7.5 KB (halogen); 128 KB covers an engine with
	// room to grow without letting an unbounded body eat the timeout.
	maxMetricsBytes   = 128 << 10
	defaultHealthPath = "/health"
)

// Prober reads an engine's request count over HTTP.
type Prober struct {
	client *http.Client
	cfg    config.LoadProbeConfig
}

// New builds a Prober from the (boot-validated) load_probe config. The client
// keeps connections alive between polls, and like every client that carries
// endpoint credentials it uses no environment proxy and follows no redirect to
// another host. Every read is bounded by its context.
func New(cfg config.LoadProbeConfig) *Prober {
	return &Prober{cfg: cfg, client: factory.NewBackendHTTPClient(factory.BackendClientOptions{
		MaxIdleConnsPerHost: 1,
		IdleConnTimeout:     90 * time.Second,
	})}
}

// Read returns the requests the engine is running or has queued: the health
// JSON first, then the /metrics gauges, both within load_probe.timeout. No
// usable answer gives false, which must never be confused with a load of 0.
func (p *Prober) Read(ctx context.Context, ep *domain.Endpoint) (int, bool) {
	ctx, cancel := context.WithTimeout(ctx, p.cfg.Timeout)
	defer cancel()

	base := strings.TrimRight(ep.URLString, "/")
	if active, ok := p.probeHealth(ctx, ep, base); ok {
		return active, true
	}
	return p.probeMetrics(ctx, ep, base)
}

// probeHealth reads the configured health path and lifts the configured
// numeric field (live shape: {"status":"ok","model":"qwen4exp",
// "in_flight":4,"queue_cap":40}). A missing field, a non-JSON body or a
// non-2xx answer is "not measured", not zero: engines whose /health says
// something else (halogen reports vision truth there, not counts) must fall
// through to /metrics rather than be believed as idle.
func (p *Prober) probeHealth(ctx context.Context, ep *domain.Endpoint, base string) (int, bool) {
	path := p.cfg.HealthPath
	if path == "" {
		path = defaultHealthPath
	}
	field := p.cfg.ActiveField
	if field == "" {
		field = "in_flight"
	}

	body, ok := p.getBytes(ctx, base+path, maxHealthBytes, ep)
	if !ok {
		return 0, false
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return 0, false
	}
	raw, ok := fields[field]
	if !ok {
		return 0, false
	}
	var active float64
	if err := json.Unmarshal(raw, &active); err != nil {
		return 0, false
	}

	return int(active), true
}

// probeMetrics reads /metrics and derives the admitted-request count from the
// engine gauges. Preference order, by measured fidelity on this fleet:
//   - radiance:http_queue_depth  - the HTTP-layer admitted count, byte-for-byte
//     equal to /health in_flight (verified 2026-11-03 under 4 concurrent
//     generations). Despite the dashboard label, it is NOT a waiting-only gauge.
//   - vllm:num_requests_running + vllm:num_requests_waiting - the vLLM-shaped
//     equivalent, summed.
//   - llamacpp:requests_processing + llamacpp:requests_deferred - the same pair
//     from llama.cpp and halogen.
//
// Values are summed across label series (multi-engine endpoints report one
// line per engine). Line parsing is deliberately naive (strip labels, parse
// "name value"): no Prometheus dependency for two gauges.
func (p *Prober) probeMetrics(ctx context.Context, ep *domain.Endpoint, base string) (int, bool) {
	body, ok := p.getBytes(ctx, base+"/metrics", maxMetricsBytes, ep)
	if !ok {
		return 0, false
	}

	var (
		queue   float64
		running float64
		waiting float64
	)
	seenQueue, seenPair := false, false
	for line := range strings.SplitSeq(string(body), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name := line
		if i := strings.IndexAny(name, " {"); i >= 0 {
			name = name[:i]
		}
		valueField := line[strings.LastIndexByte(line, ' ')+1:]
		value, err := strconv.ParseFloat(valueField, 64)
		if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
			// A NaN/Inf gauge (scraped during an engine reload, or the
			// "+Inf" a Prometheus histogram prints) says nothing about
			// occupancy: skip the line. If no finite line of a gauge
			// remains, that source is ABSENT, never believed as 0.
			continue
		}
		switch name {
		case "radiance:http_queue_depth":
			queue += value
			seenQueue = true
		case "vllm:num_requests_running", "llamacpp:requests_processing":
			running += value
			seenPair = true
		case "vllm:num_requests_waiting", "llamacpp:requests_deferred":
			waiting += value
			seenPair = true
		}
	}

	switch {
	case seenQueue:
		return int(queue), true
	case seenPair:
		return int(running + waiting), true
	default:
		return 0, false
	}
}

// getBytes GETs url and returns a capped body.
// Non-2xx, transport error, or deadline => not ok (absence, never 0). The
// endpoint's custom headers and auth are sent, auth winning: a credential-gated
// engine answers 401 to a bare /health, and an unauthenticated prober would
// then never get a reading from that fleet.
func (p *Prober) getBytes(ctx context.Context, url string, limit int, ep *domain.Endpoint) ([]byte, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, false
	}
	for name, value := range ep.Headers {
		req.Header.Set(name, value)
	}
	if ep.AuthHeaderName != "" && ep.AuthHeaderValue != "" {
		req.Header.Set(ep.AuthHeaderName, ep.AuthHeaderValue)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)))
	if err != nil {
		return nil, false
	}
	return body, true
}
