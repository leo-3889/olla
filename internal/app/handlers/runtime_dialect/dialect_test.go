package runtime_dialect

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

//go:fix inline
func f(v float64) *float64 { return new(v) }

func TestSaturationSelectPerKind(t *testing.T) {
	// vLLM publishes the scheduler queue and the running gauge (V1 colon
	// spelling, underscore spelling for pre-V1 builds).
	c := Select("vllm", map[string]float64{
		"vllm:num_requests_running": 4,
		"vllm:num_requests_waiting": 2,
	})
	assert.Equal(t, f(4), c.RequestsRunning)
	assert.Equal(t, f(2), c.QueueDepth)
	c = Select("vllm", map[string]float64{
		"vllm_num_requests_running": 1,
		"vllm_num_requests_waiting": 9,
	})
	assert.Equal(t, f(1), c.RequestsRunning)
	assert.Equal(t, f(9), c.QueueDepth)

	// Radiance exposes its running gauge and its own HTTP queue gauge.
	c = Select("radiance", map[string]float64{
		"vllm:num_requests_running": 6,
		"radiance:http_queue_depth": 3,
	})
	assert.Equal(t, f(6), c.RequestsRunning)
	assert.Equal(t, f(3), c.QueueDepth)

	// llama.cpp reports running requests; it has no scheduler queue, so
	// QueueDepth stays nil (honest absence -> a dash, never a zero).
	c = Select("llamacpp", map[string]float64{
		"llamacpp:requests_running": 5,
	})
	assert.Equal(t, f(5), c.RequestsRunning)
	assert.Nil(t, c.QueueDepth)
	c = Select("llamacpp", map[string]float64{
		"llamacpp_requests_running": 2,
	})
	assert.Equal(t, f(2), c.RequestsRunning)
}

func TestRunningAndWaitingColumnsInDisplayOrder(t *testing.T) {
	// Radiance-capable fleet: the queue column is relabelled Waiting and
	// Running renders as its own sibling column immediately before it.
	cols := UnionColumns([]string{"radiance"})
	require.Len(t, cols, 4)
	assert.Equal(t, []string{"generation_tps", "prefill_tps", "requests_running", "queue_depth"},
		[]string{cols[0].Key, cols[1].Key, cols[2].Key, cols[3].Key})
	assert.Equal(t, "Running", cols[2].Label)
	assert.Equal(t, UnitCount, cols[2].Unit)
	// Running and Waiting headline window statistics (the peak, and the queue
	// sampled at that peak), so they are windowed columns like the rates.
	assert.True(t, cols[2].Windowed)
	// No dialect help text names a window LENGTH: this package knows backends,
	// not timing, and the manifest builder prepends the real window where that
	// constant lives (a help text naming a window the provider does not compute
	// is a lie in the tooltip).
	for _, c := range cols {
		assert.NotRegexp(t, `the last [0-9]+`, c.Help, "column %s must not hardcode a window", c.Key)
	}
	assert.Equal(t, "Waiting", cols[3].Label)
	assert.Equal(t, UnitCount, cols[3].Unit)

	// Mixed fleet: every dialect declares Running before Waiting, and the
	// first declarer owns the label (llamacpp sorts first).
	cols = UnionColumns([]string{"radiance", "llamacpp", "vllm"})
	require.Len(t, cols, 4)
	assert.Equal(t, "requests_running", cols[2].Key)
	assert.Equal(t, "Running", cols[2].Label)
	assert.Equal(t, "queue_depth", cols[3].Key)
	assert.Equal(t, "Waiting", cols[3].Label)
	// S8: every dialect column carries header help (window/source/aggregate).
	for _, c := range cols {
		assert.NotEmpty(t, c.Help, "column %s must ship help text", c.Key)
	}

	// A llama.cpp-only fleet honestly has no Waiting column.
	cols = UnionColumns([]string{"llamacpp"})
	keys := make([]string, 0, len(cols))
	for _, c := range cols {
		keys = append(keys, c.Key)
	}
	assert.Equal(t, []string{"generation_tps", "prefill_tps", "requests_running"}, keys)
}
