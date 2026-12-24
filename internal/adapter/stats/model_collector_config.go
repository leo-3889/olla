package stats

// ModelCollectorConfig provides configuration options for the ModelCollector
type ModelCollectorConfig struct {

	// PercentileTrackerType specifies which percentile tracker to use ("reservoir", "simple", default: "reservoir")
	PercentileTrackerType string

	// MaxTrackedModels bounds memory. Models are never evicted, so the figures
	// always cover the whole time since start; once the cap is reached, models
	// not seen before are counted together under OtherModels (default: 500)
	MaxTrackedModels int

	// PercentileSampleSize is the size of the reservoir for percentile calculation (default: 100)
	PercentileSampleSize int

	// EnableDetailedStats enables detailed model-endpoint statistics tracking (default: true)
	EnableDetailedStats bool
}

// DefaultModelCollectorConfig returns the default configuration
func DefaultModelCollectorConfig() *ModelCollectorConfig {
	return &ModelCollectorConfig{
		MaxTrackedModels:      500,
		PercentileSampleSize:  100,
		EnableDetailedStats:   true,
		PercentileTrackerType: "reservoir",
	}
}

// Validate ensures the configuration values are reasonable
func (c *ModelCollectorConfig) Validate() *ModelCollectorConfig {
	if c.MaxTrackedModels <= 0 {
		c.MaxTrackedModels = 500
	}
	if c.PercentileSampleSize <= 0 {
		c.PercentileSampleSize = 100
	}
	if c.PercentileTrackerType == "" {
		c.PercentileTrackerType = "reservoir"
	}
	return c
}
