package handlers

import (
	"cmp"
	"encoding/json"
	"hash"
	"hash/fnv"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/thushan/olla/internal/core/ports"

	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/util"
	"github.com/thushan/olla/pkg/format"
)

type EndpointSummary struct {
	RuntimeMetrics  *EndpointRuntimeMetrics `json:"runtime_metrics,omitempty"`
	AvgLatencyMs    *int64                  `json:"avg_latency_ms,omitempty"`
	NextCheckAt     *time.Time              `json:"next_check_at,omitempty"`
	HealthCheckAt   *time.Time              `json:"health_check_at,omitempty"`
	LastModelSyncAt *time.Time              `json:"last_model_sync_at,omitempty"`
	// GenerationTokens / PrefillTokens split the endpoint's lifetime token
	// production by counter: the integral of llm_runtime generation_tokens_total
	// / prompt_tokens_total over the EFFECTIVE token window = min(
	// metrics_source.influx.token_lookback, the bucket's measured retention),
	// summed from per-UTC-day parts. Pointer + omitempty:
	// nil (key ABSENT) in sampler mode, while no day part of the window carries
	// that field, and for endpoints with no counter rows - the UI renders a dash,
	// never a fabricated 0. A raw counter cannot answer "ever" (it resets on
	// restart); the per-day integral can. The cost rollups are NOT the source (a
	// lossy downstream derivation). Pre-rename rows under ghost endpoint ids are
	// NOT credited to the current id.
	GenerationTokens *int64 `json:"generation_tokens,omitempty"`
	PrefillTokens    *int64 `json:"prefill_tokens,omitempty"`
	// KVCacheReusePercent is prefix-cache reuse in percent (0..100). THE BASIS IS
	// PER ENGINE and the number alone does not disclose it, so the dashboard must
	// present it as per-engine semantics:
	//   - radiance / vLLM-family engines publish the engine's own
	//     prefix_cache_hit_ratio gauge; the value is that gauge, measured SINCE
	//     ENGINE BOOT, so it RESETS on every engine restart and is a fresh
	//     window's rate, not a lifetime ratio.
	//   - llama.cpp-family engines publish no such gauge; the value is the
	//     ratio of the counter day-integrals over the effective token window:
	//     cached / (cached + computed) - prompt_tokens_total counts COMPUTED
	//     (non-cached) prompt tokens, so it is a term of the denominator,
	//     not the denominator (the ratio is <= 100 by construction) - a
	//     windowed ratio that survives a restart and lags far more slowly.
	// The two are NOT comparable with each other. Key ABSENT (dash) when the
	// engine publishes neither signal, when its gauge is older than
	// metrics_source.influx.stale_after, when the window has no cached-token
	// rows, or in sampler mode.
	KVCacheReusePercent *float64 `json:"kv_cache_reuse_percent,omitempty"`
	// RequestsWindow is the gateway proxy request counter DELTA over the
	// 10-minute reporting window (the same window every other windowed
	// column uses), sampled at the ~10s status poll. RequestsWindowMS is
	// the span the delta covers. Pointer + omitempty: a window that
	// crosses a gateway restart (the counter decreased - the repo
	// convention for a reset) serves ABSENT, never a clamped number, and
	// the UI dashes it.
	RequestsWindow   *int64   `json:"requests_window,omitempty"`
	RequestsWindowMS *float64 `json:"requests_window_ms,omitempty"`
	Name             string   `json:"name"`
	Type             string   `json:"type"`
	Status           string   `json:"status"`
	LastModelSync    string   `json:"last_model_sync,omitempty"`
	HealthCheck      string   `json:"health_check"`
	ResponseTime     string   `json:"response_time,omitempty"`
	SuccessRate      string   `json:"success_rate"`
	Issues           string   `json:"issues,omitempty"`
	URL              string   `json:"url"`
	// ID is a stable, opaque identifier derived from the SANITISED endpoint
	// URL (scheme+host+port+path) via buildEndpointIDs, so credentials in the
	// query string cannot influence it and credential rotation leaves it
	// unchanged. Siblings that share a sanitised form get a positional
	// disambiguator assigned by sorted (secret-independent) sibling order.
	// See buildEndpointIDs and stableEndpointID.
	ID      string `json:"id"`
	Traffic string `json:"traffic"`
	// KVCacheReuseBasis names the basis of the percent above in operator words
	// (see runtimeMetricsProvider.KVCacheReuseBasis): the two per-engine bases
	// are not comparable - a prefix-cache gauge reading and a token-window
	// ratio answer different questions - so the payload says which one a cell
	// shows and the UI repeats it. Present exactly when KVCacheReusePercent is
	// present.
	KVCacheReuseBasis string `json:"kv_cache_reuse_basis,omitempty"`
	Priority          int    `json:"priority"`
	ModelCount        int    `json:"model_count"`
	// RequestCount is the LIFETIME gateway proxy counter (xsync, since
	// gateway process start) - kept for API consumers; the Endpoints table
	// headlines Requests with RequestsWindow (below), not this.
	RequestCount int64 `json:"request_count"`
	// Additive dashboard fields, existing fields above are unchanged.
	// min/max latency follow the same plain-zero convention as RequestCount
	// for no-traffic endpoints; avg_latency_ms is a pointer so a no-traffic
	// endpoint omits the field rather than emitting a misleading 0.
	MinLatencyMs      int64 `json:"min_latency_ms"`
	MaxLatencyMs      int64 `json:"max_latency_ms"`
	ActiveConnections int64 `json:"active_connections"`
	// GenerationTokensPartial / PrefillTokensPartial disclose that the
	// token sums above are best-effort LOWER BOUNDS: at least one day
	// window is missing from the sum (cold-boot backfill in flight, or a
	// day query failed and was skipped). Rendered in the cell tooltip.
	GenerationTokensPartial bool `json:"generation_tokens_partial,omitempty"`
	PrefillTokensPartial    bool `json:"prefill_tokens_partial,omitempty"`
}

type EndpointStatusResponse struct {
	Timestamp     time.Time         `json:"timestamp"`
	Endpoints     []EndpointSummary `json:"endpoints"`
	TotalCount    int               `json:"total_count"`
	HealthyCount  int               `json:"healthy_count"`
	RoutableCount int               `json:"routable_count"`
}

const (
	healthyStatus = "healthy"
	// noTrafficSuccessRate is surfaced for both endpoint- and system-level
	// success_rate whenever there is no traffic to compute a real rate from.
	noTrafficSuccessRate = "N/A"
)

func (a *Application) endpointsStatusHandler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// get everyone all at once, then deal with it ted.
	allEndpoints, healthyEndpoints, routableEndpoints, err := a.getEndpointCounts(ctx)
	if err != nil {
		http.Error(w, "Failed to get endpoint data", http.StatusInternalServerError)
		return
	}

	endpointStats := a.statsCollector.GetEndpointStats()
	connectionStats := a.statsCollector.GetConnectionStats()
	modelMap, _ := a.modelRegistry.GetEndpointModelMap(ctx)
	// IDs are derived once from the full endpoint set so siblings that share
	// a sanitised URL get deterministic positional disambiguators, and every
	// payload (status/endpoints, status, status/models) sees the same ID for
	// the same endpoint from the same snapshot.
	endpointIDs := buildEndpointIDs(allEndpoints)
	summaries := make([]EndpointSummary, 0, len(allEndpoints))

	for _, endpoint := range allEndpoints {
		summary := a.buildEndpointSummaryOptimised(endpoint, endpointStats, connectionStats, modelMap, endpointIDs[endpoint.URLString])
		a.recordRequestsRing(endpoint.URLString, endpointStats, time.Now(), &summary)
		summaries = append(summaries, summary)
	}

	slices.SortFunc(summaries, func(a, b EndpointSummary) int {
		if c := cmp.Compare(b.Priority, a.Priority); c != 0 {
			return c
		}
		// Within a priority band, healthy comes before anything else.
		aHealthy, bHealthy := a.Status == healthyStatus, b.Status == healthyStatus
		if aHealthy != bHealthy {
			if aHealthy {
				return -1
			}
			return 1
		}
		// Tie-breaker for deterministic ordering across polls: the input
		// slice comes from map iteration, so without a final comparison
		// equal-priority same-health endpoints reorder between polls purely
		// from map-iteration randomisation. Name first, then ID for the
		// pathological case of two endpoints sharing a name. ID (not the
		// sanitised URL) because sanitisation strips query/fragment and two
		// distinct endpoints can share a display URL, which would leave the
		// comparison tied and ordering unstable again.
		return cmp.Or(
			cmp.Compare(a.Name, b.Name),
			cmp.Compare(a.ID, b.ID),
		)
	})

	// create a response with minimal mallocs
	response := EndpointStatusResponse{
		Timestamp:     time.Now(),
		TotalCount:    len(allEndpoints),
		HealthyCount:  len(healthyEndpoints),
		RoutableCount: len(routableEndpoints),
		Endpoints:     summaries,
	}

	body, err := json.Marshal(response)
	if err != nil {
		http.Error(w, "Failed to encode response", http.StatusInternalServerError)
		return
	}
	writeJSONWithETag(w, r, body, hashEndpointStatusResponse(&response))
}

func (a *Application) buildEndpointSummaryOptimised(endpoint *domain.Endpoint, statsMap map[string]ports.EndpointStats, connectionStats map[string]int64, modelMap map[string]*domain.EndpointModels, endpointID string) EndpointSummary {
	url := endpoint.URLString
	stats, hasStats := statsMap[url]
	models := modelMap[url]

	summary := EndpointSummary{
		Name:              endpoint.Name,
		Type:              endpoint.Type,
		Status:            endpoint.Status.String(),
		Priority:          endpoint.Priority,
		ID:                endpointID,
		URL:               sanitiseDisplayURL(url),
		ActiveConnections: connectionStats[url],
	}

	if models != nil {
		summary.ModelCount = len(models.Models)
		if !models.LastUpdated.IsZero() {
			summary.LastModelSync = format.TimeAgo(models.LastUpdated)
			latm := models.LastUpdated
			summary.LastModelSyncAt = &latm
		}
	}

	if !endpoint.LastChecked.IsZero() {
		summary.HealthCheck = format.TimeAgo(endpoint.LastChecked)
		lc := endpoint.LastChecked
		summary.HealthCheckAt = &lc
		if endpoint.LastLatency > 0 {
			summary.ResponseTime = format.Latency(endpoint.LastLatency.Milliseconds())
		}
	}

	if !endpoint.NextCheckTime.IsZero() {
		nc := endpoint.NextCheckTime
		summary.NextCheckAt = &nc
	}

	if hasStats {
		summary.RequestCount = stats.TotalRequests
		summary.Traffic = format.Bytes(util.SafeUint64(stats.TotalBytes))
		if stats.TotalRequests > 0 {
			successRate := (float64(stats.SuccessfulRequests) * 100.0) / float64(stats.TotalRequests)
			summary.SuccessRate = format.Percentage(successRate)
			// Min/max/avg are only meaningful with traffic; min/max follow the
			// plain-zero convention of RequestCount, avg is a pointer so it is
			// omitted entirely when there is no traffic.
			summary.MinLatencyMs = stats.MinLatency
			summary.MaxLatencyMs = stats.MaxLatency
			avg := stats.AverageLatency
			summary.AvgLatencyMs = &avg
		} else {
			summary.SuccessRate = noTrafficSuccessRate
		}
	} else {
		summary.SuccessRate = noTrafficSuccessRate
	}

	summary.Issues = a.getEndpointIssuesSummaryOptimised(endpoint, stats, hasStats)
	if a.runtimeMetrics != nil {
		summary.RuntimeMetrics = a.runtimeMetrics.Snapshot(endpoint)
		// Lifetime counters by endpoint NAME (the Influx endpoint tag equals
		// the olla endpoint Name): a configured endpoint with no rows, an
		// errored lifetime leg, or sampler mode leaves each key absent.
		if gen, ok := a.runtimeMetrics.LifetimeGeneration(endpoint.Name); ok {
			summary.GenerationTokens = &gen
		}
		if prefill, ok := a.runtimeMetrics.LifetimePrefill(endpoint.Name); ok {
			summary.PrefillTokens = &prefill
		}
		// T3: the lower-bound flag is window-wide; disclose it per field
		// only where that field's sum is actually served (so it must run
		// AFTER the assignments above).
		if a.runtimeMetrics.LifetimeTokensPartial() {
			summary.GenerationTokensPartial = summary.GenerationTokens != nil
			summary.PrefillTokensPartial = summary.PrefillTokens != nil
		}
		if kv, ok := a.runtimeMetrics.KVCacheReusePercent(endpoint.Name); ok {
			summary.KVCacheReusePercent = &kv
			summary.KVCacheReuseBasis = a.runtimeMetrics.KVCacheReuseBasis(endpoint.Name)
		}
	}

	return summary
}

// requestsRingSample is one point of the per-endpoint request-counter ring.
type requestsRingSample struct {
	at    time.Time
	total int64
}

// recordRequestsRing appends this poll's lifetime counter to the endpoint's
// ring (window: requestsWindow) and serves the window delta on the summary.
// This column is requestsWindow's only reader: the runtime envelope's avg and
// max are per-day (runtimeStatsStart), so the two are not one window. An endpoint with
// no collector stats records nothing (nothing to diff). A DECREASE between
// consecutive samples is a process restart - a request counter never
// legitimately decreases (repo convention: countersReset, Flux
// difference(nonNegative:true)) - so the pre-reset samples are dropped and
// the window serves ABSENT until enough post-reset samples accumulate to
// cover a window again.
func (a *Application) recordRequestsRing(url string, statsMap map[string]ports.EndpointStats, now time.Time, summary *EndpointSummary) {
	stats, ok := statsMap[url]
	if !ok {
		return
	}
	a.requestsRingsMu.Lock()
	defer a.requestsRingsMu.Unlock()
	if a.requestsRings == nil {
		a.requestsRings = map[string][]requestsRingSample{}
	}
	ring := a.requestsRings[url]
	if n := len(ring); n > 0 && stats.TotalRequests < ring[n-1].total {
		ring = nil // counter reset: the old window cannot be diffed honestly
	}
	ring = append(ring, requestsRingSample{at: now, total: stats.TotalRequests})
	cutoff := now.Add(-requestsWindow)
	i := 0
	for i < len(ring) && ring[i].at.Before(cutoff) {
		i++
	}
	ring = ring[i:]
	a.requestsRings[url] = ring
	if len(ring) >= 2 {
		window := ring[len(ring)-1].total - ring[0].total
		span := ring[len(ring)-1].at.Sub(ring[0].at).Seconds() * 1000
		summary.RequestsWindow = &window
		summary.RequestsWindowMS = &span
	}
}

func (a *Application) getEndpointIssuesSummaryOptimised(endpoint *domain.Endpoint, stats ports.EndpointStats, hasStats bool) string {
	if endpoint.Status == domain.StatusHealthy && endpoint.ConsecutiveFailures == 0 {
		return ""
	}

	if endpoint.Status == domain.StatusOffline || endpoint.Status == domain.StatusUnhealthy {
		return "unavailable"
	}

	if endpoint.ConsecutiveFailures > 3 {
		return "unstable"
	}

	if hasStats && stats.TotalRequests > 10 {
		if stats.SuccessfulRequests*100 < stats.TotalRequests*90 {
			return "low success rate"
		}
	}

	return ""
}

// stableEndpointID derives the base (no-sibling) stable identifier from the
// SANITISED endpoint URL (scheme+host+port+path only). RawQuery and Fragment
// are NOT part of the hash, so credentials embedded in the query string can
// neither influence the public ID nor leak through it, and credential
// rotation leaves the value unchanged. It is the fallback path for callers
// that have no sibling context (e.g. a stale model-map key with no
// repository match).
//
// Status handlers with the full endpoint set MUST call buildEndpointIDs
// instead: when two configured endpoints collapse to the same sanitised form
// (differing only by query string or fragment), buildEndpointIDs assigns each
// a deterministic positional disambiguator so they remain distinct, which a
// pure per-URL hash cannot do.
//
// FNV-1a 32-bit rendered as base36 mirrors the stableId() hash the dashboard
// already uses client-side for DOM ids (web/dashboard/src/lib/dom-id.js), so
// both layers derive identity the same way. A 32-bit hash is not injective -
// two distinct URLs can theoretically collide - but that is an acceptable,
// collision-resistant trade-off at realistic fleet sizes (tens to low
// hundreds of endpoints), not a correctness requirement.
func stableEndpointID(raw string) string {
	return hashIDString(sanitiseDisplayURL(raw))
}

// hashIDString renders the FNV-1a 32-bit hash of s as base36. The base and
// disambiguated ID paths share this so every ID format is the same shape.
func hashIDString(s string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(s))
	return strconv.FormatUint(uint64(h.Sum32()), 36)
}

// buildEndpointIDs derives a stable, opaque ID for every endpoint in the set
// and returns a URL-keyed map for O(1) lookup by the status handlers.
//
// IDs are derived from the SANITISED URL (scheme+host+port+path) so
// query-embedded secrets neither influence the value nor leak through a
// public identifier, and credential rotation leaves the ID unchanged.
//
// Endpoints that collapse to the same sanitised form (differing only by query
// string or fragment) get a deterministic positional suffix "base-N", where N
// is the sibling's position in its collision group. Siblings are sorted on
// the operator-chosen, secret-independent Name field so a credential
// rotation in one sibling's query cannot reshuffle suffixes; the raw URL is
// only a final tiebreaker for the pathological same-Name same-sanitised-URL
// case, where the IDs remain distinct regardless of which sibling gets which
// suffix.
//
// The same input set always yields the same mapping, so /internal/status,
// /internal/status/endpoints and /internal/status/models emit identical IDs
// for the same endpoint as long as they build from the same repository
// snapshot. Nil endpoints are skipped (defensive; the repository does not
// yield nil entries today).
func buildEndpointIDs(endpoints []*domain.Endpoint) map[string]string {
	if len(endpoints) == 0 {
		return map[string]string{}
	}

	// Group endpoints by their sanitised form. Every group larger than one is
	// a collision the display URL cannot break on its own.
	groups := make(map[string][]*domain.Endpoint, len(endpoints))
	for _, ep := range endpoints {
		if ep == nil {
			continue
		}
		key := sanitiseDisplayURL(ep.URLString)
		groups[key] = append(groups[key], ep)
	}

	ids := make(map[string]string, len(endpoints))
	for _, siblings := range groups {
		base := hashIDString(sanitiseDisplayURL(siblings[0].URLString))
		if len(siblings) == 1 {
			ids[siblings[0].URLString] = base
			continue
		}
		// Sort on Name so suffix assignment is secret-independent; raw URL is
		// only a final tiebreaker for the same-Name same-sanitised-URL case,
		// where IDs stay distinct regardless of the suffix each gets.
		// Accepted limitation: when siblings ALSO share the same Name, the
		// raw-URL tiebreak means rotating a credential in one sibling's query
		// string can swap which one gets "-0" vs "-1" (doubly-pathological:
		// requires matching Name AND matching sanitised URL). Not fixed by
		// hashing the query (reintroduces the secret-influence sanitisation
		// removed) or persistent UUIDs (disproportionate for a DOM anchor).
		slices.SortFunc(siblings, func(a, b *domain.Endpoint) int {
			return cmp.Or(
				cmp.Compare(a.Name, b.Name),
				cmp.Compare(a.URLString, b.URLString),
			)
		})
		for i, ep := range siblings {
			ids[ep.URLString] = base + "-" + strconv.Itoa(i)
		}
	}
	return ids
}

// hashEndpointStatusResponse computes the FNV-1a ETag for the
// /internal/status/endpoints payload, excluding the top-level Timestamp and
// the relative time-ago renderings (health_check, last_model_sync) that change
// every poll.
func hashEndpointStatusResponse(resp *EndpointStatusResponse) string {
	h := fnv.New64a()
	for i := range resp.Endpoints {
		hashEndpointSummary(h, &resp.Endpoints[i])
	}
	hashEtagInt64(h, int64(resp.TotalCount))
	hashEtagInt64(h, int64(resp.HealthyCount))
	hashEtagInt64(h, int64(resp.RoutableCount))
	return formatEtag(h)
}

// hashEndpointSummary feeds only the stable/semantic fields of one
// EndpointSummary the dashboard actually needs to detect a change: identity,
// status, config and the counters/metrics that only move when something real
// happened. Deliberately excluded, beyond the already-skipped relative
// strings (HealthCheck, LastModelSync):
//
//   - NextCheckAt/HealthCheckAt/LastModelSyncAt: these advance on every
//     health-check / model-sync tick (30s probes, see internal/adapter/health)
//     even when nothing rendered has changed. Hashing them raw churned the
//     ETag twice per minute under zero traffic; hashing them NOT AT ALL was
//     worse - a 304 froze the dashboard's "Last chk / Next chk" columns
//     indefinitely, and those columns render these very fields while the
//     header claims live data. They are hashed through hashMinuteBucket:
//     coarse UTC minutes, so an idle endpoint costs at most one extra 200 per
//     minute and the rendered (minute-truncated) instants can never lag
//     behind a cache hit.
//   - RuntimeMetrics SampledAt/AvailableSince: they advance on every sampler
//     scrape even when every rendered value is unchanged, churning the ETag
//     on an idle opted-in endpoint; hashEndpointRuntimeMetrics feeds only the
//     values and the stale flag. The dashboard renders no instant from them.
//
// ResponseTime is kept: it renders from endpoint.LastLatency, an absolute
// measurement that only changes when a real request completes, not the wall
// clock.
func hashEndpointSummary(h hash.Hash, s *EndpointSummary) {
	hashEtagString(h, s.ID)
	hashEtagString(h, s.Name)
	hashEtagString(h, s.Type)
	hashEtagString(h, s.Status)
	hashEtagString(h, s.URL)
	hashEtagString(h, s.SuccessRate)
	hashEtagString(h, s.ResponseTime)
	hashEtagString(h, s.Issues)
	hashEtagInt64(h, int64(s.Priority))
	hashEtagInt64(h, int64(s.ModelCount))
	hashEtagInt64(h, s.RequestCount)
	hashEtagInt64Ptr(h, s.RequestsWindow)
	// RequestsWindowMS is the poll-cycle span (a clock, not a signal): it
	// grows with every poll, so hashing it would break 304 every cycle.
	// The delta it qualifies IS hashed.
	_ = s.RequestsWindowMS
	hashEtagInt64(h, s.MinLatencyMs)
	hashEtagInt64(h, s.MaxLatencyMs)
	hashEtagInt64(h, s.ActiveConnections)
	hashEndpointRuntimeMetrics(h, s.RuntimeMetrics)
	hashEtagInt64Ptr(h, s.AvgLatencyMs)
	// The lifetime sums move once per cost cycle (5 min) and the reuse gauge on
	// every sampled scrape, so hashing them costs at most one extra 200 per
	// endpoint per cycle - and NOT hashing them would freeze the columns on a
	// 304 while the numbers moved.
	hashEtagInt64Ptr(h, s.GenerationTokens)
	hashEtagInt64Ptr(h, s.PrefillTokens)
	hashEtagFloat64Ptr(h, s.KVCacheReusePercent)
	hashEtagString(h, strconv.FormatBool(s.GenerationTokensPartial))
	hashEtagString(h, strconv.FormatBool(s.PrefillTokensPartial))
	// The basis string is a per-engine constant (changes only when the engine
	// starts/stops publishing its gauge), so it costs no extra 200s in steady
	// state - and NOT hashing it would let a basis flip ride through a 304.
	hashEtagString(h, s.KVCacheReuseBasis)
	hashMinuteBucket(h, s.NextCheckAt)
	hashMinuteBucket(h, s.HealthCheckAt)
	hashMinuteBucket(h, s.LastModelSyncAt)
}

// hashMinuteBucket folds a wall-clock instant down to its UTC minute. The
// dashboard truncates these fields to minute precision when rendering, so
// anything finer carries no visible information - hashing at the minute keeps
// the ETag honest about what a 304 would hide without letting
// second-granularity probe ticks defeat caching. nil hashes as "".
func hashMinuteBucket(h hash.Hash, t *time.Time) {
	if t == nil {
		hashEtagString(h, "")
		return
	}
	hashEtagString(h, t.UTC().Truncate(time.Minute).Format(time.RFC3339))
}

// unparseableURLSentinel is returned by sanitiseDisplayURL when url.Parse
// rejects the input. It must never be the raw string: a parse failure can
// occur on a credentialed URL (e.g. a space inside the password), and
// returning the input verbatim would surface those credentials in the
// status/dashboard JSON. The sentinel is a value an operator can still
// recognise as "this endpoint's URL is malformed" without exposing what was
// inside it. Config-load validation only catches URLs that parse, so an
// unparseable credentialed URL is reachable here.
const unparseableURLSentinel = "[unparseable url]"

// sanitiseDisplayURL strips userinfo, query and fragment from an endpoint URL
// before it is surfaced in any status/dashboard JSON. Credentials must
// never appear in a URL string in responses; the endorsed credential path is
// the auth config block, which is held as json:"-" fields on domain.Endpoint
// and never reaches this layer. RawQuery and Fragment are stripped wholesale
// rather than allowlisting "safe" params: query strings on inference backends
// are not part of the operator-facing identity of an endpoint and a per-key
// allowlist is a maintenance trap. On any parse error the sentinel above is
// returned so the operator sees a diagnosable placeholder, never the raw
// input: a credential-bearing URL that fails to parse must not leak.
func sanitiseDisplayURL(raw string) string {
	if raw == "" {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return unparseableURLSentinel
	}
	parsed.User = nil
	parsed.RawQuery = ""
	parsed.Fragment = ""
	parsed.RawFragment = ""
	return parsed.String()
}
