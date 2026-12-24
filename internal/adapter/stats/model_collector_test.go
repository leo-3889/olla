package stats

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
)

// Time spent on failed requests must not be divided among the successes.
func TestModelCollector_LatencyCoversSuccessesOnly(t *testing.T) {
	mc := NewModelCollectorWithConfig(nil)
	ep := &domain.Endpoint{Name: "ep"}
	mc.RecordModelRequest("m", ep, StatusSuccess, 300*time.Millisecond, 10)
	mc.RecordModelRequest("m", ep, "error", time.Minute, 0)

	s := mc.GetModelStats()["m"]
	require.EqualValues(t, 300, s.AverageLatency)
	require.EqualValues(t, 2, s.TotalRequests)
	require.EqualValues(t, 1, s.FailedRequests)

	e := mc.GetModelEndpointStats()["m"]["ep"]
	require.EqualValues(t, 300, e.AverageLatency)
	require.EqualValues(t, 2, e.RequestCount)
}

func TestModelCollector_AbortsStayOutOfSuccessAndFailure(t *testing.T) {
	mc := NewModelCollectorWithConfig(nil)
	mc.RecordModelAbort("m")

	s := mc.GetModelStats()["m"]
	require.EqualValues(t, 1, s.AbortedRequests)
	require.Zero(t, s.TotalRequests)
	require.Zero(t, s.FailedRequests)
	require.WithinDuration(t, time.Now(), s.LastRequested, time.Minute)
}

func TestModelCollector_UsageTotalsAndWeightedSpeed(t *testing.T) {
	mc := NewModelCollectorWithConfig(nil)
	mc.RecordModelUsage("m", ports.ModelUsage{HasTokens: true, InputTokens: 100, CachedTokens: 40, OutputTokens: 10, GenerationMs: 1000, TTFTMs: 50})
	mc.RecordModelUsage("m", ports.ModelUsage{HasTokens: true, InputTokens: 200, OutputTokens: 900, GenerationMs: 9000, TTFTMs: 150})
	mc.RecordModelUsage("m", ports.ModelUsage{TTFTMs: 100}) // no usage reported

	s := mc.GetModelStats()["m"]
	require.EqualValues(t, 2, s.TokenRequests)
	require.EqualValues(t, 300, s.InputTokens)
	require.EqualValues(t, 910, s.OutputTokens)
	require.EqualValues(t, 40, s.CachedTokens)
	require.EqualValues(t, 3, s.TTFTRequests)
	require.EqualValues(t, 100, s.AverageTTFT)
	require.InDelta(t, 91, s.TokensPerSecond, 0.01)
}

// The figures are labelled "since Olla started", so an idle model must keep
// its row and past the cap only new names may be merged.
func TestModelCollector_NeverForgetsAModel(t *testing.T) {
	mc := NewModelCollectorWithConfig(&ModelCollectorConfig{MaxTrackedModels: 3})
	for i := range 3 {
		mc.RecordModelRequest(fmt.Sprintf("m%d", i), nil, StatusSuccess, time.Millisecond, 1)
	}
	idle, _ := mc.models.Load("m0")
	idle.lastRequested = time.Now().Add(-48 * time.Hour).UnixNano()

	mc.RecordModelRequest("late-a", nil, StatusSuccess, time.Millisecond, 1)
	mc.RecordModelRequest("late-b", nil, StatusSuccess, time.Millisecond, 1)
	mc.RecordModelUsage("late-b", ports.ModelUsage{HasTokens: true, InputTokens: 7})
	mc.RecordModelRequest("m1", nil, StatusSuccess, time.Millisecond, 1)

	s := mc.GetModelStats()
	require.Len(t, s, 4)
	require.EqualValues(t, 1, s["m0"].TotalRequests)
	require.EqualValues(t, 2, s["m1"].TotalRequests)
	require.EqualValues(t, 2, s[OtherModels].TotalRequests)
	require.EqualValues(t, 7, s[OtherModels].InputTokens)
}
