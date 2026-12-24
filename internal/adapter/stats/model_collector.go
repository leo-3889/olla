package stats

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/puzpuzpuz/xsync/v4"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
)

// OtherModels is the row that collects models first seen after
// MaxTrackedModels names are already tracked.
const OtherModels = "(other)"

// ModelCollector tracks model-specific statistics
type ModelCollector struct {
	models         *xsync.Map[string, *modelData]
	modelEndpoints *xsync.Map[string, *xsync.Map[string, *modelEndpointData]]

	config *ModelCollectorConfig
}

type modelData struct {

	// Percentile tracking
	percentileTracker  PercentileTracker
	totalRequests      *xsync.Counter
	successfulRequests *xsync.Counter
	failedRequests     *xsync.Counter
	totalBytes         *xsync.Counter
	totalLatency       *xsync.Counter // successful requests only

	// Routing effectiveness
	routingHits      *xsync.Counter
	routingMisses    *xsync.Counter
	routingFallbacks *xsync.Counter

	abortedRequests *xsync.Counter
	tokenRequests   *xsync.Counter
	inputTokens     *xsync.Counter
	outputTokens    *xsync.Counter
	cachedTokens    *xsync.Counter
	ttftRequests    *xsync.Counter
	totalTTFT       *xsync.Counter

	// Tokens and time of the requests whose generation time is known.
	speedTokens *xsync.Counter
	speedMicros *xsync.Counter

	name string

	lastRequested int64 // Keep atomic for timestamp

	latencyMu sync.Mutex // Used for thread-safe percentile tracker access
}

type modelEndpointData struct {
	requestCount      *xsync.Counter
	successCount      *xsync.Counter
	totalLatency      *xsync.Counter // successful requests only
	endpointName      string
	modelName         string
	lastUsed          atomic.Int64
	consecutiveErrors atomic.Int32
}

// NewModelCollectorWithConfig creates a new ModelCollector with custom configuration
func NewModelCollectorWithConfig(config *ModelCollectorConfig) *ModelCollector {
	if config == nil {
		config = DefaultModelCollectorConfig()
	}
	config.Validate()

	return &ModelCollector{
		models:         xsync.NewMap[string, *modelData](),
		modelEndpoints: xsync.NewMap[string, *xsync.Map[string, *modelEndpointData]](),
		config:         config,
	}
}

func (mc *ModelCollector) RecordModelRequest(model string, endpoint *domain.Endpoint, status string, latency time.Duration, bytes int64) {
	if model == "" {
		return
	}

	now := time.Now().UnixNano()
	latencyMs := latency.Milliseconds()

	// Update model stats
	model = mc.trackedName(model)
	data := mc.getOrInitModel(model, now)
	data.totalRequests.Inc()
	data.totalBytes.Add(bytes)
	atomic.StoreInt64(&data.lastRequested, now)

	if status == StatusSuccess {
		data.successfulRequests.Inc()
		data.totalLatency.Add(latencyMs)
		mc.recordLatency(data, latencyMs)
	} else {
		data.failedRequests.Inc()
	}

	// Update model-endpoint stats only if detailed stats are enabled
	if mc.config.EnableDetailedStats && endpoint != nil {
		mc.updateModelEndpointStats(model, endpoint, status, latencyMs, now)
	}
}

// RecordModelAbort counts a request the client gave up on. It is kept apart
// from successes and failures, so neither the success rate nor latency moves.
func (mc *ModelCollector) RecordModelAbort(model string) {
	if model == "" {
		return
	}
	now := time.Now().UnixNano()
	data := mc.getOrInitModel(mc.trackedName(model), now)
	data.abortedRequests.Inc()
	atomic.StoreInt64(&data.lastRequested, now)
}

// RecordModelUsage adds what a successful response reported about itself.
// The request must already have been counted by RecordModelRequest.
func (mc *ModelCollector) RecordModelUsage(model string, usage ports.ModelUsage) {
	if model == "" {
		return
	}
	data := mc.getOrInitModel(mc.trackedName(model), time.Now().UnixNano())
	if usage.TTFTMs > 0 {
		data.ttftRequests.Inc()
		data.totalTTFT.Add(usage.TTFTMs)
	}
	if !usage.HasTokens {
		return
	}
	data.tokenRequests.Inc()
	data.inputTokens.Add(usage.InputTokens)
	data.outputTokens.Add(usage.OutputTokens)
	data.cachedTokens.Add(usage.CachedTokens)
	if usage.OutputTokens > 0 && usage.GenerationMs > 0 {
		data.speedTokens.Add(usage.OutputTokens)
		data.speedMicros.Add(int64(usage.GenerationMs * 1000))
	}
}

// trackedName returns the row a model is counted under. The size check races
// with concurrent first requests, so the cap can be overshot by a few rows.
func (mc *ModelCollector) trackedName(model string) string {
	if _, ok := mc.models.Load(model); ok || mc.models.Size() < mc.config.MaxTrackedModels {
		return model
	}
	return OtherModels
}

func (mc *ModelCollector) RecordModelError(model string, endpoint *domain.Endpoint, errorType string) {
	if !mc.config.EnableDetailedStats || model == "" || endpoint == nil {
		return
	}
	model = mc.trackedName(model)

	endpointMap, _ := mc.modelEndpoints.LoadOrStore(model, xsync.NewMap[string, *modelEndpointData]())
	if data, ok := endpointMap.Load(endpoint.Name); ok {
		data.consecutiveErrors.Add(1)
	}
}

func (mc *ModelCollector) GetModelStats() map[string]ports.ModelStats {
	result := make(map[string]ports.ModelStats)

	mc.models.Range(func(name string, data *modelData) bool {
		stats := mc.calculateModelStats(data)
		result[name] = stats
		return true
	})

	return result
}

func (mc *ModelCollector) GetModelEndpointStats() map[string]map[string]ports.EndpointModelStats {
	result := make(map[string]map[string]ports.EndpointModelStats)

	// Return empty map if detailed stats are disabled
	if !mc.config.EnableDetailedStats {
		return result
	}

	mc.modelEndpoints.Range(func(modelName string, endpointMap *xsync.Map[string, *modelEndpointData]) bool {
		endpointStats := make(map[string]ports.EndpointModelStats)

		endpointMap.Range(func(endpointName string, data *modelEndpointData) bool {
			stats := mc.calculateEndpointModelStats(data)
			endpointStats[endpointName] = stats
			return true
		})

		result[modelName] = endpointStats
		return true
	})

	return result
}

func (mc *ModelCollector) getOrInitModel(model string, now int64) *modelData {
	data, _ := mc.models.LoadOrCompute(model, func() (*modelData, bool) {
		var tracker PercentileTracker

		// Create appropriate percentile tracker based on config
		switch mc.config.PercentileTrackerType {
		case "simple":
			tracker = NewSimpleStatsTracker()
		default: // "reservoir"
			tracker = NewReservoirSampler(mc.config.PercentileSampleSize)
		}

		return &modelData{
			name:               model,
			percentileTracker:  tracker,
			lastRequested:      now,
			totalRequests:      xsync.NewCounter(),
			successfulRequests: xsync.NewCounter(),
			failedRequests:     xsync.NewCounter(),
			totalBytes:         xsync.NewCounter(),
			totalLatency:       xsync.NewCounter(),
			routingHits:        xsync.NewCounter(),
			routingMisses:      xsync.NewCounter(),
			routingFallbacks:   xsync.NewCounter(),
			abortedRequests:    xsync.NewCounter(),
			tokenRequests:      xsync.NewCounter(),
			inputTokens:        xsync.NewCounter(),
			outputTokens:       xsync.NewCounter(),
			cachedTokens:       xsync.NewCounter(),
			ttftRequests:       xsync.NewCounter(),
			totalTTFT:          xsync.NewCounter(),
			speedTokens:        xsync.NewCounter(),
			speedMicros:        xsync.NewCounter(),
		}, false
	})
	return data
}

func (mc *ModelCollector) recordLatency(data *modelData, latencyMs int64) {
	data.latencyMu.Lock()
	defer data.latencyMu.Unlock()

	if data.percentileTracker != nil {
		data.percentileTracker.Add(latencyMs)
	}
}

func (mc *ModelCollector) updateModelEndpointStats(model string, endpoint *domain.Endpoint, status string, latencyMs int64, now int64) {
	endpointMap, _ := mc.modelEndpoints.LoadOrStore(model, xsync.NewMap[string, *modelEndpointData]())

	data, _ := endpointMap.LoadOrCompute(endpoint.Name, func() (*modelEndpointData, bool) {
		d := &modelEndpointData{
			endpointName: endpoint.Name,
			modelName:    model,
			requestCount: xsync.NewCounter(),
			successCount: xsync.NewCounter(),
			totalLatency: xsync.NewCounter(),
		}
		// Set inside the creation callback, before the entry is published.
		d.lastUsed.Store(now)
		return d, false
	})

	data.requestCount.Inc()
	data.lastUsed.Store(now)

	if status == StatusSuccess {
		data.successCount.Inc()
		data.totalLatency.Add(latencyMs)
		data.consecutiveErrors.Store(0)
	} else {
		data.consecutiveErrors.Add(1)
	}
}

func (mc *ModelCollector) calculateModelStats(data *modelData) ports.ModelStats {
	total := data.totalRequests.Value()
	successful := data.successfulRequests.Value()
	failed := data.failedRequests.Value()
	totalLatency := data.totalLatency.Value()

	var avgLatency int64
	if successful > 0 {
		avgLatency = totalLatency / successful
	}

	ttftRequests := data.ttftRequests.Value()
	var avgTTFT int64
	if ttftRequests > 0 {
		avgTTFT = data.totalTTFT.Value() / ttftRequests
	}

	var tokensPerSecond float64
	if micros := data.speedMicros.Value(); micros > 0 {
		tokensPerSecond = float64(data.speedTokens.Value()) * 1e6 / float64(micros)
	}

	// Calculate percentiles
	p95, p99 := mc.calculatePercentiles(data)

	return ports.ModelStats{
		Name:               data.name,
		TotalRequests:      total,
		SuccessfulRequests: successful,
		FailedRequests:     failed,
		TotalBytes:         data.totalBytes.Value(),
		AverageLatency:     avgLatency,
		P95Latency:         p95,
		P99Latency:         p99,
		LastRequested:      time.Unix(0, atomic.LoadInt64(&data.lastRequested)),
		RoutingHits:        data.routingHits.Value(),
		RoutingMisses:      data.routingMisses.Value(),
		RoutingFallbacks:   data.routingFallbacks.Value(),
		AbortedRequests:    data.abortedRequests.Value(),
		TokenRequests:      data.tokenRequests.Value(),
		InputTokens:        data.inputTokens.Value(),
		OutputTokens:       data.outputTokens.Value(),
		CachedTokens:       data.cachedTokens.Value(),
		TTFTRequests:       ttftRequests,
		AverageTTFT:        avgTTFT,
		TokensPerSecond:    tokensPerSecond,
	}
}

func (mc *ModelCollector) calculatePercentiles(data *modelData) (p95, p99 int64) {
	data.latencyMu.Lock()
	defer data.latencyMu.Unlock()

	if data.percentileTracker != nil {
		// Use the efficient percentile tracker
		_, p95, p99 = data.percentileTracker.GetPercentiles()
		return p95, p99
	}

	// No tracker available
	return 0, 0
}

func (mc *ModelCollector) calculateEndpointModelStats(data *modelEndpointData) ports.EndpointModelStats {
	requestCount := data.requestCount.Value()
	successCount := data.successCount.Value()

	var successRate float64
	if requestCount > 0 {
		successRate = float64(successCount) / float64(requestCount) * 100
	}

	var avgLatency int64
	if successCount > 0 {
		avgLatency = data.totalLatency.Value() / successCount
	}

	return ports.EndpointModelStats{
		EndpointName:      data.endpointName,
		ModelName:         data.modelName,
		RequestCount:      requestCount,
		SuccessRate:       successRate,
		AverageLatency:    avgLatency,
		LastUsed:          time.Unix(0, data.lastUsed.Load()),
		ConsecutiveErrors: int(data.consecutiveErrors.Load()),
	}
}
