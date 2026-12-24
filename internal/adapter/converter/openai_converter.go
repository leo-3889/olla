package converter

import (
	"slices"
	"time"

	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
)

// OpenAIModelResponse represents the OpenAI-compatible format response
type OpenAIModelResponse struct {
	Object string            `json:"object"`
	Data   []OpenAIModelData `json:"data"`
}

// OpenAIModelData represents a single model in OpenAI format. Capabilities and
// InputModalities are extensions (omitted when the model takes text only): OpenAI's
// list has no capability field, so clients that gate image upload read one of these.
// The capabilities shape follows radiance's own /v1/models.
type OpenAIModelData struct {
	Capabilities    *OpenAICapabilities `json:"capabilities,omitempty"`
	ID              string              `json:"id"`
	Object          string              `json:"object"`
	OwnedBy         string              `json:"owned_by"`
	InputModalities []string            `json:"input_modalities,omitempty"`
	Created         int64               `json:"created"`
}

// OpenAICapabilities advertises image input for a model or alias.
type OpenAICapabilities struct {
	Image  bool `json:"image"`
	Vision bool `json:"vision"`
}

// ApplyImageInput stamps image-input support on d when caps (olla capability names)
// include vision.
func (d *OpenAIModelData) ApplyImageInput(caps []string) {
	if slices.Contains(caps, "vision") {
		d.Capabilities = &OpenAICapabilities{Image: true, Vision: true}
		d.InputModalities = []string{"text", "image"}
	}
}

// OpenAIConverter converts models to OpenAI-compatible format
type OpenAIConverter struct {
	*BaseConverter
}

// NewOpenAIConverter creates a new OpenAI format converter
func NewOpenAIConverter() ports.ModelResponseConverter {
	return &OpenAIConverter{
		BaseConverter: NewBaseConverter("openai"),
	}
}

func (c *OpenAIConverter) GetFormatName() string {
	return "openai"
}

func (c *OpenAIConverter) ConvertToFormat(models []*domain.UnifiedModel, filters ports.ModelFilters) (any, error) {
	filtered := filterModels(models, filters)

	data := make([]OpenAIModelData, 0, len(filtered))
	for _, model := range filtered {
		data = append(data, c.convertModel(model))
	}

	return OpenAIModelResponse{
		Object: objectList,
		Data:   data,
	}, nil
}

func (c *OpenAIConverter) convertModel(model *domain.UnifiedModel) OpenAIModelData {
	// OLLA-85: [Unification] Models with different digests fail to unify correctly.
	// we need to use first alas as ID for routing compatibility
	// to make sure the returned model ID can be used for requests
	modelID := model.ID
	if len(model.Aliases) > 0 {
		modelID = model.Aliases[0].Name
	}

	data := OpenAIModelData{
		ID:      modelID,
		Object:  objectModel,
		Created: time.Now().Unix(),
		OwnedBy: "olla",
	}
	data.ApplyImageInput(model.Capabilities)
	return data
}
