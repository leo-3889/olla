// Package runtime_dialect owns per-backend knowledge for runtime metric
// sampling: which Prometheus series a backend publishes for each signal, how
// raw values must be interpreted, and which dashboard columns that backend
// can fill. It deliberately knows nothing about timing, windowing or the
// payload wire format - the sampler owns aggregates, the envelope owns the
// payload.
//
// Adding a backend means adding ONE file here that registers a Dialect: the
// sampler scrapes it, the envelope carries whatever it produced and the
// dashboard manifest advertises its columns without any further edits.
package runtime_dialect

// Units and column keys are wire contract: the embedded dashboard renders
// them verbatim and the envelope uses the same key vocabulary, so rename
// them only together with the dashboard.
const (
	UnitTokS    = "tok_s"
	UnitPercent = "percent"
	UnitCount   = "count"
	// UnitMs is reserved for latency-style signals (time to first token,
	// inter-token latency) a future dialect may declare; the dashboard
	// renders it as "412ms" / "1.2s".
	UnitMs = "ms"
)

const (
	KeyGenerationTPS       = "generation_tps"
	KeyPrefillTPS          = "prefill_tps"
	KeyKVCacheUsagePercent = "kv_cache_usage_percent"
	KeyQueueDepth          = "queue_depth"
	KeyRequestsRunning     = "requests_running"
)

// Counters is the engine-neutral set of raw signals a dialect selects out of
// a Prometheus exposition. A nil field means the backend does not publish
// that signal and the derived metric stays absent from the payload.
type Counters struct {
	GenerationTokens, GenerationSeconds *float64
	PrefillTokens, PrefillSeconds       *float64
	// Raw prefix-cache counters: vLLM counts cache lookups, llama.cpp forks
	// count cached prompt tokens. The gateway derives no hit-rate metric from
	// them; they are sampled so counter-reset detection (countersReset) sees
	// every series the engine moves.
	CacheHits, CacheQueries                  *float64
	CachedPromptTokens, ComputedPromptTokens *float64
	KVUsage                                  *float64
	// Backend-computed instantaneous gauges, used for a signal whose
	// counter pair is absent from the exposition (radiance publishes native
	// rate gauges alongside - or instead of - its counters).
	GenRate, PrefillRate *float64
	// Saturation and speculative-decode gauges.
	QueueDepth, RequestsRunning, SpecAcceptPercent *float64
}

// Column declares one dashboard column this dialect can fill.
type Column struct {
	Key   string
	Label string
	Unit  string
	// Help explains the column to the operator: the window, the source
	// (gateway proxy counters vs engine metrics via sampler/ollametrics),
	// the aggregate, and the known ceiling. Published verbatim on the
	// dashboard manifest as the header tooltip; the dashboard's built-in
	// defaults mirror these strings (bootstrap.svelte.ts).
	Help     string
	Windowed bool
}

// Column help texts are wire contract: the manifest publishes them verbatim as
// the header tooltips. Each names the HEADLINE statistic, the SUB-ROW, the
// SOURCE, the AGGREGATE and the known ceiling; the staleness sentence states
// the honest ceiling of the whole-envelope blanking (all engine-runtime cells
// blank together). No window length appears here on purpose - this package
// knows backends, not timing, and the manifest builder (ui_config) prepends
// the basis ("Basis: since 00:00 local today") where that code lives.
const (
	HelpGeneration = "Headline = the day MAXIMUM; sub-row = today's average, the arithmetic mean of every reading that carried throughput (an engine at rest is not counted). Source: engine-reported generation throughput (gateway sampler scrape, or the ollametrics Influx copy of the engine's own rate gauge; where an engine publishes no gauge, its token-counter deltas). The peak is the highest sample at the scrape interval, not a true peak. Blanks with the whole runtime envelope when the source is stale."
	HelpPrefill    = "Headline = the day MAXIMUM; sub-row = today's average, the arithmetic mean of every reading that carried throughput (an engine at rest is not counted). Source: engine-reported prefill throughput (gateway sampler scrape, or the ollametrics Influx copy of the engine's own rate gauge; where an engine publishes no gauge, its token-counter deltas). The peak is the highest sample at the scrape interval, not a true peak. Blanks with the whole runtime envelope when the source is stale."
	HelpRunning    = "Headline = the day MAXIMUM of the engine's running-requests gauge; sub-row = today's average of the same gauge (gateway sampler scrape or ollametrics). The peak is the highest sample at the scrape interval, not a true peak. Blanks with the runtime envelope when the source is stale."
	HelpWaiting    = "Headline = queue_depth sampled AT THE TIMESTAMP of the day maximum of Running (both engine gauges are written per scrape at identical timestamps). Dash = no paired sample in the window - never the current value, never 0. Source: whichever backlog gauge the engine family publishes, which is NOT the same queue across families: the vLLM dialect reads the engine scheduler's waiting count (vllm:num_requests_waiting) while the Radiance dialect reads its HTTP front queue before admission (radiance:http_queue_depth), so do not compare this number between engine families. Blanks with the runtime envelope when the source is stale."
	// HelpGenerationEngine is the radiance variant: the same shape plus the
	// engine-wide batch-aggregate caveat the envelope states for scoped kinds.
	HelpGenerationEngine = "Headline = the day MAXIMUM; sub-row = today's average, the arithmetic mean of every reading that carried throughput (an engine at rest is not counted). Engine-wide batch aggregate across concurrent requests, not per-stream speed (gateway sampler scrape or the ollametrics Influx copy of the engine's rate gauges). The peak is the highest sample at the scrape interval, not a true peak. Blanks with the whole runtime envelope when the source is stale."
)

// Dialect describes one backend family.
type Dialect struct {
	// Select projects a parsed exposition into engine-neutral counters.
	Select func(values map[string]float64) Counters
	// Kind is the canonical runtime kind (config.CanonicalRuntimeKind).
	Kind string
	// Columns lists what backends of this kind can render, in display
	// order: the manifest union publishes the columns in this order, so
	// Running precedes Waiting wherever both exist. Signals that render
	// attached to a column (speculative acceptance) are not columns.
	Columns []Column
	// EngineScoped marks whose throughput values are engine-wide batch
	// aggregates across concurrent requests rather than per-stream speed;
	// the envelope states it so the UI never guesses from the kind.
	EngineScoped bool
}

var registry = map[string]Dialect{}

// Register adds a dialect to the registry. Duplicate kinds or incomplete
// dialects are programming errors (every call site is an init func).
func Register(d Dialect) {
	if d.Kind == "" || d.Select == nil {
		panic("runtime_dialect: dialect needs Kind and Select")
	}
	if _, dup := registry[d.Kind]; dup {
		panic("runtime_dialect: duplicate dialect " + d.Kind)
	}
	registry[d.Kind] = d
}

// For returns the dialect registered for a canonical kind.
func For(kind string) (Dialect, bool) {
	d, ok := registry[kind]
	return d, ok
}

// Known reports whether a canonical kind has a sampling dialect. Keeping
// this the single sampling gate means config may validate a wider
// vocabulary, but an unregistered kind is always reported, never guessed.
func Known(kind string) bool {
	_, ok := registry[kind]
	return ok
}

// Select projects an exposition through one dialect. Unknown kinds sample
// nothing rather than silently falling back onto another backend.
func Select(kind string, values map[string]float64) Counters {
	d, ok := registry[kind]
	if !ok {
		return Counters{}
	}
	return d.Select(values)
}

// EngineScoped reports whether throughput from this kind must carry the
// engine-wide-aggregate caveat.
func EngineScoped(kind string) bool {
	d, ok := registry[kind]
	return ok && d.EngineScoped
}

// UnionColumns merges the column sets of the given kinds for the dashboard
// manifest: kinds are de-duplicated in sorted order so the output is stable
// across restarts, unregistered kinds contribute nothing, and the first
// dialect to declare a key owns its label.
func UnionColumns(kinds []string) []Column {
	seenKind := map[string]bool{}
	seenKey := map[string]bool{}
	var out []Column
	// Sorting the kind list (instead of registry iteration) keeps the
	// manifest byte-stable for one config.
	kinds = append([]string(nil), kinds...)
	sortStrings(kinds)
	for _, kind := range kinds {
		d, ok := registry[kind]
		if !ok || seenKind[kind] {
			continue
		}
		seenKind[kind] = true
		for _, c := range d.Columns {
			if seenKey[c.Key] {
				continue
			}
			seenKey[c.Key] = true
			out = append(out, c)
		}
	}
	return out
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// first returns the first name present in the exposition, nil if none.
func first(values map[string]float64, names ...string) *float64 {
	for _, name := range names {
		if v, ok := values[name]; ok {
			c := v
			return &c
		}
	}
	return nil
}

// normalisePercent maps a 0..1 ratio gauge to percent; values already in
// percent pass through.
func normalisePercent(v *float64) *float64 {
	if v == nil {
		return nil
	}
	n := *v
	if n >= 0 && n <= 1 {
		n *= 100
	}
	return &n
}

// scaledRatioPercent converts a documented 0..1 ratio gauge to percent.
// Unlike normalisePercent it never passes a >1 value through: these gauges
// are documented ratios, so anything else is a backend bug, not a percent.
func scaledRatioPercent(v *float64) *float64 {
	if v == nil {
		return nil
	}
	n := 100 * *v
	return &n
}

// vllmKVUsageNames chains the spellings vLLM builds have used for the KV
// cache usage gauge across releases (radiance emits the same compat names).
var vllmKVUsageNames = []string{"vllm:kv_cache_usage_ratio", "vllm_kv_cache_usage_ratio", "vllm:kv_cache_usage_perc", "vllm_kv_cache_usage_perc", "vllm:gpu_cache_usage_perc", "vllm_gpu_cache_usage_perc"}
