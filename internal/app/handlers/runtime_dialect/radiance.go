package runtime_dialect

func selectRadiance(values map[string]float64) Counters {
	return Counters{
		GenerationTokens:  first(values, "radiance:decode_tokens_total"),
		GenerationSeconds: first(values, "radiance:engine_step_seconds_decode_total"),
		PrefillTokens:     first(values, "radiance:prefill_tokens_total"),
		PrefillSeconds:    first(values, "radiance:engine_step_seconds_prefill_total"),
		GenRate:           first(values, "radiance:decode_tokens_per_second"),
		PrefillRate:       first(values, "radiance:prefill_tokens_per_second"),
		KVUsage:           normalisePercent(first(values, vllmKVUsageNames...)),
		QueueDepth:        first(values, "radiance:http_queue_depth"),
		RequestsRunning:   first(values, "vllm:num_requests_running"),
		SpecAcceptPercent: scaledRatioPercent(first(values, "radiance:draft_acceptance_ratio")),
	}
}

func init() {
	Register(Dialect{
		// Radiance exposes engine-wide batch-aggregate rates across all
		// concurrent requests, not a per-stream speed.
		Kind:         "radiance",
		EngineScoped: true,
		Select:       selectRadiance,
		Columns: []Column{
			{Key: KeyGenerationTPS, Label: "Generation", Unit: UnitTokS, Windowed: true, Help: HelpGenerationEngine},
			{Key: KeyPrefillTPS, Label: "Prefill", Unit: UnitTokS, Windowed: true, Help: HelpPrefill},
			{Key: KeyRequestsRunning, Label: "Running", Unit: UnitCount, Windowed: true, Help: HelpRunning},
			{Key: KeyQueueDepth, Label: "Waiting", Unit: UnitCount, Windowed: true, Help: HelpWaiting},
		},
	})
}
