package handlers

import (
	"log/slog"
	"testing"

	"github.com/thushan/olla/internal/adapter/registry"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/logger"
)

// An alias in the OpenAI listing advertises image input when any live carrier takes
// images, so clients that gate image upload on /v1/models offer it for `big`.
func TestAliasOpenAIData_AdvertisesImageInputFromLiveCarriers(t *testing.T) {
	t.Parallel()
	log := logger.NewPlainStyledLogger(slog.New(slog.DiscardHandler))
	a := &Application{aliasResolver: registry.NewAliasResolver(map[string][]string{
		"big":  {"ds41", "qwen4exp"},
		"text": {"scribe"},
	}, log)}
	models := []*domain.UnifiedModel{
		{ID: "ds41", Capabilities: []string{"text-generation", "vision"},
			SourceEndpoints: []domain.SourceEndpoint{{EndpointURL: "http://gpubox"}}},
		{ID: "scribe", Capabilities: []string{"text-generation"},
			SourceEndpoints: []domain.SourceEndpoint{{EndpointURL: "http://gpubox"}}},
	}
	index := buildLiveModelIndex(models, map[string]bool{"http://gpubox": true})

	got := map[string]bool{}
	for _, d := range a.aliasOpenAIData(index) {
		got[d.ID] = d.Capabilities != nil && d.Capabilities.Image && len(d.InputModalities) == 2
	}
	if !got["big"] {
		t.Error("big must advertise image input")
	}
	if got["text"] {
		t.Error("a text-only alias must not advertise image input")
	}
}
