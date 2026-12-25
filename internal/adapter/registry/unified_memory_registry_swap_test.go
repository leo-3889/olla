package registry

import (
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thushan/olla/internal/core/domain"
)

// An engine that swaps its resident model re-registers a list without the old one.
// The unified view must drop the endpoint from the model that left, or an alias whose
// first entry is that model keeps routing to a host that answers 404 for it
// (2026-12-14: gpubox swapped ds41 -> qwen4exp and `big` kept rewriting to ds41).
func TestUnifiedRegistry_ModelSwapOnOneEndpoint(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const gpubox = "http://gpubox:8000"
	r := NewUnifiedMemoryModelRegistry(createTestLogger(), nil, nil, nil)
	ep := raceEndpoint("gpubox", gpubox)
	big := NewAliasResolver(map[string][]string{"big": {"ds41", "qwen4exp"}}, createTestLogger())

	register := func(names ...string) {
		t.Helper()
		models := make([]*domain.ModelInfo, 0, len(names))
		for _, n := range names {
			models = append(models, raceModel(n, "sha-"+n))
		}
		require.NoError(t, r.RegisterModelsWithEndpoint(ctx, ep, models))
		r.WaitForUnification()
	}
	served := func(name string) []string {
		t.Helper()
		eps, _ := r.GetEndpointsForModel(ctx, name)
		return eps
	}
	pick := func() string {
		t.Helper()
		m, err := big.ResolveEndpoints(ctx, "big", r)
		require.NoError(t, err)
		return m[gpubox]
	}

	register("ds41")
	assert.Equal(t, "ds41", pick())

	register("qwen4exp")
	assert.Empty(t, served("ds41"), "ds41 left the endpoint and must not be offered")
	_, err := r.GetUnifiedModel(ctx, "ds41")
	assert.Error(t, err, "ds41 has no endpoint left and must not resolve")
	assert.Equal(t, []string{gpubox}, served("qwen4exp"))
	assert.Equal(t, "qwen4exp", pick(), "big must fall through to the model actually served")

	register("ds41", "qwen4exp")
	assert.Equal(t, "ds41", pick(), "with both resident, the first alias entry wins")

	register("ds41")
	assert.Empty(t, served("qwen4exp"))
	assert.Equal(t, "ds41", pick())
}

// A model that leaves one endpoint but stays on another keeps only the survivor.
func TestUnifiedRegistry_ModelLeavesOneOfTwoEndpoints(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	r := NewUnifiedMemoryModelRegistry(createTestLogger(), nil, nil, nil)
	a, b := raceEndpoint("a", "http://a:8000"), raceEndpoint("b", "http://b:8000")
	shared := raceModel("shared", "sha-shared")

	require.NoError(t, r.RegisterModelsWithEndpoint(ctx, a, []*domain.ModelInfo{shared}))
	require.NoError(t, r.RegisterModelsWithEndpoint(ctx, b, []*domain.ModelInfo{shared}))
	r.WaitForUnification()

	require.NoError(t, r.RegisterModelsWithEndpoint(ctx, a, []*domain.ModelInfo{raceModel("other", "sha-other")}))
	r.WaitForUnification()

	eps, err := r.GetEndpointsForModel(ctx, "shared")
	require.NoError(t, err)
	assert.Equal(t, []string{"http://b:8000"}, eps)
}

// Unification runs in goroutines that can take the lock out of order. A list that
// arrives late must not undo a newer one, nor bring back a removed endpoint.
func TestUnifiedRegistry_SupersededListIsIgnored(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const url = "http://gpubox:8000"
	r := NewUnifiedMemoryModelRegistry(createTestLogger(), nil, nil, nil)
	ep := raceEndpoint("gpubox", url)
	oldList := []*domain.ModelInfo{raceModel("ds41", "sha-ds41")}
	newList := []*domain.ModelInfo{raceModel("qwen4exp", "sha-qwen4exp")}

	require.NoError(t, r.RegisterModelsWithEndpoint(ctx, ep, oldList)) // version 1
	require.NoError(t, r.RegisterModelsWithEndpoint(ctx, ep, newList)) // version 2
	r.WaitForUnification()

	r.unifyModelsAsync(ctx, url, 1, oldList)
	eps, err := r.GetEndpointsForModel(ctx, "qwen4exp")
	require.NoError(t, err)
	assert.Equal(t, []string{url}, eps)
	_, err = r.GetUnifiedModel(ctx, "ds41")
	require.Error(t, err)

	require.NoError(t, r.RemoveEndpoint(ctx, url))
	r.unifyModelsAsync(ctx, url, 2, newList)
	unified, err := r.GetUnifiedModels(ctx)
	require.NoError(t, err)
	assert.Empty(t, unified, "a removed endpoint must stay removed")
}

// Removal waits for the unification lock too. If the endpoint registers again before
// the removal gets it, the removal is the stale operation and must leave the new list.
func TestUnifiedRegistry_LateRemovalKeepsNewerList(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const url = "http://gpubox:8000"
	models := []*domain.ModelInfo{raceModel("qwen4exp", "sha-qwen4exp")}

	for range 20 { // which waiter gets the lock last is up to the scheduler
		r := NewUnifiedMemoryModelRegistry(createTestLogger(), nil, nil, nil)
		ep := raceEndpoint("gpubox", url)
		require.NoError(t, r.RegisterModelsWithEndpoint(ctx, ep, models)) // version 1
		r.WaitForUnification()

		r.unificationMutex.Lock()
		removed := make(chan error, 1)
		go func() { removed <- r.RemoveEndpoint(ctx, url) }()
		for !r.isNewestList(url, 2) {
			runtime.Gosched()
		}
		require.NoError(t, r.RegisterModelsWithEndpoint(ctx, ep, models)) // version 3
		r.unificationMutex.Unlock()

		require.NoError(t, <-removed)
		r.WaitForUnification()
		unified, err := r.GetUnifiedModels(ctx)
		require.NoError(t, err)
		require.Len(t, unified, 1, "the re-registered endpoint must keep its model")
	}
}
