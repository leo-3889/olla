package profile

// The package-level json identifier is jsoniter (see parsers.go), so the standard
// library arrives under its own name here.
import stdjson "encoding/json"

// OpenAICompatibleResponse is the response structure from OpenAI-compatible /v1/models endpoint
type OpenAICompatibleResponse struct {
	Object string                  `json:"object"`
	Data   []OpenAICompatibleModel `json:"data"`
}

// OpenAICompatibleModel represents a model in OpenAI-compatible response
type OpenAICompatibleModel struct {
	Created       *int64  `json:"created,omitempty"`
	OwnedBy       *string `json:"owned_by,omitempty"`
	MaxModelLen   *int64  `json:"max_model_len,omitempty"`
	ContextWindow *int64  `json:"context_window,omitempty"`
	ID            string  `json:"id"`
	Object        string  `json:"object"`
	// Capabilities is the engine-declared feature map (radiance: {"image":true,
	// "video":true}); absent on strict OpenAI servers. Kept as raw JSON so a
	// value we do not understand cannot reject the whole model list: use
	// boolCapabilities to read it.
	Capabilities stdjson.RawMessage `json:"capabilities,omitempty"`
}

// boolCapabilities reads an engine's capabilities object, keeping only the
// entries that really are booleans.
//
// Engines mix other types into the same object: radiance adds
// "reasoning_efforts":["none","minimal","low","medium","xhigh"] and null-valued
// knobs, and some servers send a plain list of capability names instead of an
// object. A strict map[string]bool rejects the entire /v1/models body over any
// of those, which shows up as a healthy endpoint serving zero models and every
// aliased request 404ing. An object we cannot read is treated as no declaration
// at all; the model itself stays valid.
func boolCapabilities(raw stdjson.RawMessage) map[string]bool {
	if len(raw) == 0 {
		return nil
	}
	var wire map[string]any
	if err := stdjson.Unmarshal(raw, &wire); err != nil {
		return nil
	}
	kept := make(map[string]bool, len(wire))
	for name, value := range wire {
		if declaration, ok := value.(bool); ok {
			kept[name] = declaration
		}
	}
	if len(kept) == 0 {
		return nil
	}
	return kept
}
