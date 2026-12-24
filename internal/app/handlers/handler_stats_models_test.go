package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/core/ports"
)

func TestModelStatsHandler_NumericFieldsAndUnknowns(t *testing.T) {
	started := time.Now().Add(-3 * time.Hour).UTC()
	app := &Application{
		StartTime: started,
		statsCollector: &mockStatusStatsCollector{modelStats: map[string]ports.ModelStats{
			"known": {
				TotalRequests: 2, SuccessfulRequests: 2, AverageLatency: 1500, P95Latency: 2000,
				TokenRequests: 1, InputTokens: 10, OutputTokens: 5, TTFTRequests: 1, AverageTTFT: 90, TokensPerSecond: 42.5,
			},
			"unknown": {AbortedRequests: 1},
		}},
	}
	rec := httptest.NewRecorder()
	app.modelStatsHandler(rec, httptest.NewRequest(http.MethodGet, "/internal/stats/models", nil))
	require.Equal(t, http.StatusOK, rec.Code)

	var got struct {
		Since  time.Time        `json:"since"`
		Models []map[string]any `json:"models"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	require.True(t, got.Since.Equal(started))

	known, unknown := got.Models[0], got.Models[1]
	require.Equal(t, "1.5s", known["average_latency"], "existing string field must stay")
	require.EqualValues(t, 1500, known["avg_latency_ms"])
	require.EqualValues(t, 0, known["cached_tokens"], "a known zero must be sent")
	require.EqualValues(t, 42.5, known["tokens_per_second"])

	require.EqualValues(t, 1, unknown["aborted_requests"])
	for _, field := range []string{"avg_latency_ms", "p95_latency_ms", "avg_ttft_ms", "tokens_per_second", "input_tokens", "output_tokens", "cached_tokens"} {
		require.NotContains(t, unknown, field, "unknown must be absent, not zero")
	}
}
