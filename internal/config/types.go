package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/thushan/olla/internal/core/domain"
)

// Config holds all configuration for the application
type Config struct {

	// ModelAliases maps a virtual model name (alias) to a list of actual model names
	// that backends may know. When a request arrives with an alias model name, olla
	// resolves it to all configured actual model names, finds endpoints that serve any
	// of them, and rewrites the model name in the request to match the selected backend.
	// Example:
	//   model_aliases:
	//     gpt-oss-120b:
	//       - gpt-oss:120b
	//       - gpt-oss-120b-MLX
	//       - gguf_gpt_oss_120b.gguf
	ModelAliases map[string][]string `yaml:"model_aliases,omitempty"`

	// ModelCapabilities declares capabilities for specific model ids -
	// operator truth for engines that advertise nothing (halogen-flash-server
	// exposes vision only in /health). Applied at discovery to EXACTLY
	// MATCHING, CURRENTLY LIVE models: an id for an absent model is inert
	// until that model is resident, and nothing is ever stamped on a model
	// that is not in the endpoint's live list.
	// Valid names: vision, audio-transcription, audio-speech.
	ModelCapabilities map[string][]string `yaml:"model_capabilities,omitempty"`
	Logging           LoggingConfig       `yaml:"logging"`
	Filename          string              `yaml:"-"`
	UnknownKeys       []UnknownKey        `yaml:"-"` // keys in the file that nothing reads
	// MetricsSource selects the dashboard runtime-metric backend
	// (sampler | influx reading the ollametrics InfluxDB).
	MetricsSource MetricsSourceConfig `yaml:"metrics_source,omitempty"`
	Health        HealthConfig        `yaml:"health"`
	Translators   TranslatorsConfig   `yaml:"translators"`
	ModelRegistry ModelRegistryConfig `yaml:"model_registry"`
	Dashboard     DashboardConfig     `yaml:"dashboard"`
	Discovery     DiscoveryConfig     `yaml:"discovery"`
	Server        ServerConfig        `yaml:"server"`
	Proxy         ProxyConfig         `yaml:"proxy"`
	Engineering   EngineeringConfig   `yaml:"engineering"`
}

// CorsConfig controls browser cross-origin access to the Olla API.
// This matters when a browser-based client (OpenWebUI, a custom dashboard, etc.)
// calls Olla from a different origin. Non-browser clients (curl, SDKs, other
// services) ignore CORS headers entirely, so enabling this has no effect on them.
//
// Security note: combining AllowCredentials=true with AllowedOrigins=["*"] is
// forbidden by the CORS spec — the browser will reject the response. Validate()
// enforces this at startup rather than letting it silently break at runtime.
//
// ExposedHeaders is intentionally left empty here; the middleware phase will
// automatically expose the full X-Olla-* response header set.
type CorsConfig struct {
	AllowedOrigins   []string `yaml:"allowed_origins"`
	AllowedMethods   []string `yaml:"allowed_methods"`
	AllowedHeaders   []string `yaml:"allowed_headers"`
	ExposedHeaders   []string `yaml:"exposed_headers"`
	MaxAge           int      `yaml:"max_age"`
	Enabled          bool     `yaml:"enabled"`
	AllowCredentials bool     `yaml:"allow_credentials"`
}

// ServerConfig holds HTTP server configuration
type ServerConfig struct {
	Host              string              `yaml:"host"`
	Cors              CorsConfig          `yaml:"cors"`
	RateLimits        ServerRateLimits    `yaml:"rate_limits"`
	RequestLimits     ServerRequestLimits `yaml:"request_limits"`
	Port              int                 `yaml:"port"`
	ReadTimeout       time.Duration       `yaml:"read_timeout"`
	ReadHeaderTimeout time.Duration       `yaml:"read_header_timeout"`
	WriteTimeout      time.Duration       `yaml:"write_timeout"`
	IdleTimeout       time.Duration       `yaml:"idle_timeout"`
	ShutdownTimeout   time.Duration       `yaml:"shutdown_timeout"`
	RequestLogging    bool                `yaml:"request_logging"`
}

// Validate checks CORS configuration for spec-violating combinations that would
// silently break browser clients at runtime rather than failing loudly at startup.
func (c *CorsConfig) Validate() error {
	if !c.Enabled {
		return nil
	}
	// rs/cors treats an empty AllowedOrigins list as allow-all, which is the
	// opposite of what an operator expects when they write allowed_origins: [].
	// Require an explicit ["*"] to opt into allow-all so the intent is unambiguous.
	if len(c.AllowedOrigins) == 0 {
		return errors.New("cors: allowed_origins must not be empty when cors is enabled; set [\"*\"] to allow all origins explicitly")
	}
	if c.MaxAge < 0 {
		return fmt.Errorf("cors.max_age must be non-negative, got %d", c.MaxAge)
	}
	// The CORS spec forbids Access-Control-Allow-Origin: * when credentials are in play.
	// Browsers will refuse the response, so this is a startup error rather than a warning.
	if c.AllowCredentials {
		if slices.Contains(c.AllowedOrigins, "*") {
			return errors.New("cors: allow_credentials=true is incompatible with allowed_origins=[\"*\"]; list explicit origins instead")
		}
	}
	return nil
}

// AccessPolicyConfig is a network-layer allow rule shared by the dashboard's
// gated zones. A request must pass both checks; there is no auth behind them,
// so network restriction is the only control.
type AccessPolicyConfig struct {
	// AllowedCIDRs is matched against the TCP-layer source from r.RemoteAddr
	// only. Proxy headers (X-Forwarded-For, X-Real-IP) are never consulted,
	// under any configuration: Olla's listener legitimately binds 0.0.0.0 and
	// trusting those headers without a separate trust mechanism would let any
	// client spoof past the gate. Required, non-empty, when the zone using
	// this policy is active.
	AllowedCIDRs []string `yaml:"allowed_cidrs"`

	// AllowedHosts is matched against r.Host with the :port suffix stripped
	// and the comparison case-insensitive. May be empty: any Host that parses
	// as an IP literal is always accepted, so an operator browsing
	// via http://192.168.1.10:40114/internal/ui/ needs no entry here. List
	// only the non-IP hostnames you want to allow (e.g. a LAN mDNS name).
	AllowedHosts []string `yaml:"allowed_hosts"`

	// allowedCIDRsParsed is populated by Validate so the hot request path
	// never re-parses. Validate must run once at startup before any handler
	// wrapped by this policy accepts a request.
	allowedCIDRsParsed []*net.IPNet
}

// DashboardConfig controls the embedded read-only admin dashboard, served from
// the existing HTTP listener at /internal/ui/.
type DashboardConfig struct {
	// AccessPolicy gates /internal/ui/* unconditionally whenever Enabled is
	// true, and - with GateInternalAPI enabled - the operational API too
	// (see GateInternalAPI).
	AccessPolicy AccessPolicyConfig `yaml:"access_policy"`

	// Enabled controls whether /internal/ui/* routes are registered at all.
	// The embedded assets are always compiled into the binary; this only
	// governs whether they are ever served.
	Enabled bool `yaml:"enabled"`

	// GateInternalAPI opts the rest of the operational API - /internal/*
	// (except the /internal/health probe) and /version - into the same
	// AccessPolicy that guards /internal/ui/*. Defaults to false: enabling
	// it would silently break deployments that scrape /internal/metrics or
	// poll the status endpoints from hosts the policy rejects. The
	// dashboard served from this process keeps working when enabled: its
	// requests originate from the operator's browser through the same
	// address classes the policy admits.
	GateInternalAPI bool `yaml:"gate_internal_api"`

	// Polling overrides the embedded dashboard's client poll intervals. Zero
	// values mean "unset" and keep the dashboard's own defaults; the values
	// are advisory (a client may be closed and reopened), so they are not
	// validated beyond being non-negative.
	Polling DashboardPollingConfig `yaml:"polling,omitempty"`
}

// DashboardPollingConfig carries optional poll-interval overrides for the
// embedded dashboard. They are published verbatim (converted to ms) on
// /internal/ui/config.json and the UI applies them to its stores.
type DashboardPollingConfig struct {
	// OverviewInterval is how often the overview/health poll runs (default 5s).
	OverviewInterval time.Duration `yaml:"overview_interval,omitempty"`
	// EndpointsInterval is how often the endpoints poll runs (default 10s).
	EndpointsInterval time.Duration `yaml:"endpoints_interval,omitempty"`
	// ModelsInterval is how often the models poll runs (default 15s).
	ModelsInterval time.Duration `yaml:"models_interval,omitempty"`
	// ObserveInterval is how often the power/cost/GPU rollups poll (default 10s).
	// These are Influx rollup queries, so a much slower cadence is reasonable.
	ObserveInterval time.Duration `yaml:"observe_interval,omitempty"`
}

// ParsedCIDRs returns the CIDR nets populated by AccessPolicyConfig.Validate.
// Returns nil if Validate has not run, which the dashboard registration helper
// treats as deny-all rather than silently allowing everything.
func (c *DashboardConfig) ParsedCIDRs() []*net.IPNet {
	return c.AccessPolicy.allowedCIDRsParsed
}

// Validate parses the access policy's CIDRs so the request path doesn't have
// to. No-op when the dashboard is disabled, so an explicit off switch validates
// clean without forcing the operator to also populate the allowlists.
//
// GateInternalAPI is enforced by the route wiring (Application.internalAPIGate),
// so a startup slog.Warn fires when it is set true, naming the effective
// state: enabling the gate moves /internal/* (health probe exempt) and
// /version behind the access policy, and scrapes from unlisted hosts will
// start receiving 403. The default (false) stays silent - the shipped
// behaviour is ungated by design.
func (c *DashboardConfig) Validate() error {
	if c.GateInternalAPI {
		slog.Warn("dashboard.gate_internal_api is enabled; the dashboard access policy now gates /internal/* (except /internal/health) and /version",
			"gate_internal_api", true,
			"reason", "requests from hosts outside dashboard.access_policy are refused with 403; point monitoring scrapes at an allowlisted host")
	}
	if !c.Enabled {
		return nil
	}
	if err := c.AccessPolicy.Validate("dashboard"); err != nil {
		return fmt.Errorf("dashboard config invalid: %w", err)
	}
	return nil
}

// ValidateAccessPolicy checks the access policy's CIDRs parse and stashes the
// parsed nets on the struct for the hot path. zone names the calling config in
// errors so the operator can tell which section has the bad entry.
func (c *AccessPolicyConfig) Validate(zone string) error {
	if len(c.AllowedCIDRs) == 0 {
		return fmt.Errorf("%s: access_policy.allowed_cidrs must not be empty", zone)
	}
	parsed := make([]*net.IPNet, 0, len(c.AllowedCIDRs))
	for _, raw := range c.AllowedCIDRs {
		_, network, err := net.ParseCIDR(raw)
		if err != nil {
			return fmt.Errorf("%s: invalid access_policy.allowed_cidrs entry %q: %w", zone, raw, err)
		}
		parsed = append(parsed, network)
	}
	c.allowedCIDRsParsed = parsed
	return nil
}

// GetAddress returns the listen address in host:port format. IPv6 hosts may be
// written bare ("::", "::1") or bracketed ("[::]") in config; both bind. A bare
// literal can't go through Sprintf("%s:%d") because ":::40114" is unparseable,
// so one pair of brackets is stripped and net.JoinHostPort re-adds them where
// the address family needs them. An empty host stays ":port" (all interfaces).
func (s *ServerConfig) GetAddress() string {
	host := s.Host
	if len(host) >= 2 && host[0] == '[' && host[len(host)-1] == ']' {
		host = host[1 : len(host)-1]
	}
	return net.JoinHostPort(host, strconv.Itoa(s.Port))
}

// ServerRequestLimits defines request size and validation limits
type ServerRequestLimits struct {
	MaxBodySize   int64 `yaml:"max_body_size"`
	MaxHeaderSize int64 `yaml:"max_header_size"`
}

// ServerRateLimits defines rate limiting configuration
type ServerRateLimits struct {
	TrustedProxyCIDRs       []string      `yaml:"trusted_proxy_cidrs"`
	TrustedProxyCIDRsParsed []*net.IPNet  // to avoid parsing every time :D
	GlobalRequestsPerMinute int           `yaml:"global_requests_per_minute"`
	PerIPRequestsPerMinute  int           `yaml:"per_ip_requests_per_minute"`
	BurstSize               int           `yaml:"burst_size"`
	HealthRequestsPerMinute int           `yaml:"health_requests_per_minute"`
	CleanupInterval         time.Duration `yaml:"cleanup_interval"`
	TrustProxyHeaders       bool          `yaml:"trust_proxy_headers"`
}

// StickySessionConfig controls KV-cache affinity routing.
// When enabled, the balancer wrapper remembers which backend handled a conversation
// and routes subsequent turns to the same backend, maximising KV-cache reuse.
type StickySessionConfig struct {
	// KeySources lists the ordered cascade of strategies used to identify a conversation.
	// The first match wins: session_header, first_user_message, prefix_hash,
	// auth_header, ip. Unknown names are rejected at startup (see Validate) -
	// they used to be skipped silently, so a typo quietly removed one layer of
	// the cascade.
	KeySources     []string `yaml:"key_sources"`
	MaxSessions    uint64   `yaml:"max_sessions"`
	IdleTTLSeconds int      `yaml:"idle_ttl_seconds"`
	// PrefixHashBytes is how many leading bytes of the messages field to hash.
	// Larger values increase hash uniqueness at the cost of slightly more CPU per request.
	PrefixHashBytes int `yaml:"prefix_hash_bytes"`
	// KeyScanBytes is how many leading bytes of the request body the handler
	// buffers before computing a key. It only matters for sources that look
	// past the opening of the messages array: an agent's system prompt is
	// typically tens of kilobytes, so first_user_message needs a budget well
	// above prefix_hash_bytes or it never reaches the user turn and
	// contributes nothing. The handler reads max(prefix_hash_bytes,
	// key_scan_bytes) and restores the body, so this is a per-request copy of
	// at most this many bytes. A longer body gets no key at all, so keep this at
	// or above server.request_limits.max_body_size: long conversations are the
	// ones that gain most from a warm cache.
	KeyScanBytes int  `yaml:"key_scan_bytes"`
	Enabled      bool `yaml:"enabled"`
}

// stickyKeySourceNames are the key_sources values balancer.ComputeStickyKey
// implements. Keep in sync with the switch in
// internal/adapter/balancer/sticky.go.
var stickyKeySourceNames = []string{"session_header", "first_user_message", "prefix_hash", "auth_header", "ip"}

// Validate rejects a key_sources entry that no affinity source implements.
// Request-time behaviour for an unknown name is to skip it silently, which
// removes that layer of the cascade without any operator-visible signal; the
// only one that was ever plausible in the field (a misspelled session_header)
// therefore looked like "sticky sessions do not work". Cheap enough to run at
// startup only, so it is checked when the feature is enabled.
func (s StickySessionConfig) Validate() error {
	if !s.Enabled {
		return nil
	}

	known := make(map[string]struct{}, len(stickyKeySourceNames))
	for _, name := range stickyKeySourceNames {
		known[name] = struct{}{}
	}

	for _, src := range s.KeySources {
		if _, ok := known[src]; !ok {
			return fmt.Errorf("key_sources: unknown source %q (valid: %s)", src, strings.Join(stickyKeySourceNames, ", "))
		}
	}

	if s.KeyScanBytes < 0 {
		return errors.New("key_scan_bytes must be >= 0")
	}
	if s.PrefixHashBytes < 0 {
		return errors.New("prefix_hash_bytes must be >= 0")
	}

	return nil
}

// ProxyConfig holds proxy-specific configuration
type ProxyConfig struct {
	ProfileFilter *domain.FilterConfig `yaml:"profile_filter,omitempty"`

	// LoadProbe arms the assignment-time occupancy probe used by
	// proxy.load_balancer: "least-load". Off by default: with Enabled false, or
	// with any other balancer, the gateway is byte-identical to a build without
	// the feature - no probe round is ever issued. Boot-validated via
	// LoadProbeConfig.Validate.
	LoadProbe    LoadProbeConfig `yaml:"load_probe"`
	Engine       string          `yaml:"engine"`
	LoadBalancer string          `yaml:"load_balancer"`
	Profile      string          `yaml:"profile"`
	// RetryOnStatus arms backend-error failover: backend HTTP status codes
	// (4xx/5xx, e.g. [429, 503]) that rotate the request to the next endpoint
	// BEFORE the first response byte reaches the client. A rotated-away refusal
	// is never forwarded; tried endpoints are excluded exactly like the
	// connection-error path. Suppressions are the same: once any byte is
	// flushed (streaming started) the response passes through untouched.
	// Empty (default) = byte-identical to a gateway without the feature:
	// status codes reach the client as the backend answered. Boot-validated
	// via ProxyConfig.Validate - entries must be 4xx/5xx.
	RetryOnStatus  []int               `yaml:"retry_on_status"`
	StickySessions StickySessionConfig `yaml:"sticky_sessions"`
	// BusyQueueDepth is the FLEET-DEFAULT arm for load-aware Busy steering: a
	// probe-healthy endpoint whose engine queue depth (admitted count:
	// processing + queued, not the waiting queue alone) is at or above this
	// value is graded Busy (routable, SWRR weight 0.3) so NEW conversations
	// steer away from a saturating node before it starts refusing.
	// Default 8; 0 = off fleet-wide. Individual endpoints override it with
	// their own busy_queue_depth (endpoint config), which is how a fleet mixes
	// thresholds per host. Nothing is graded while the resolved threshold is
	// 0 or the queue signal is absent or older than 90s.
	// Requires runtime_metrics on the endpoint: the queue signal is the engine
	// scrape under the sampler, and the llm_runtime queue_depth gauge under
	// metrics_source influx (influxRuntimeMetricsProvider.QueueDepthFor), so
	// grading is armed in BOTH metrics modes. It stays inert when the queue
	// signal is absent, zero, or older than 90s.
	BusyQueueDepth        int           `yaml:"busy_queue_depth"`
	ConnectionTimeout     time.Duration `yaml:"connection_timeout"`
	ConnectionKeepAlive   time.Duration `yaml:"connection_keep_alive"`
	ResponseTimeout       time.Duration `yaml:"response_timeout"`
	ReadTimeout           time.Duration `yaml:"read_timeout"`
	ResponseHeaderTimeout time.Duration `yaml:"response_header_timeout"`
	TLSHandshakeTimeout   time.Duration `yaml:"tls_handshake_timeout"`
	RetryBackoff          time.Duration `yaml:"retry_backoff"` // Deprecated: unused, set proxy.retry instead. TODO: Removal: v0.1.0
	StreamBufferSize      int           `yaml:"stream_buffer_size"`
	MaxRetries            int           `yaml:"max_retries"` // Deprecated: unused, set proxy.retry instead. TODO: Removal: v0.1.0
	Retry                 RetryConfig   `yaml:"retry"`
}

// RetryConfig controls failover between endpoints for a single request. Only
// connection failures fail over; timeouts and HTTP error statuses do not.
type RetryConfig struct {
	MaxAttempts   int  `yaml:"max_attempts"`   // 0 = every eligible endpoint once
	Enabled       bool `yaml:"enabled"`        // false = one attempt, no failover
	NonIdempotent bool `yaml:"non_idempotent"` // allow POST/PATCH/DELETE to fail over after a connection failure
}

// Validate rejects a retry_on_status entry that is not a 4xx/5xx code. The
// failover this key arms exists for BACKEND REFUSALS (429 rate-limit, 503
// unavailable): a 2xx/3xx entry describes nothing to recover from, and a 0,
// negative, or 6xx+ entry is a typo that would silently match no response,
// making the feature look broken in the field. A bad entry is therefore a
// boot error, not a request-time no-op - same precedent as
// StickySessions.Validate, where a misspelled key_source used to be skipped
// silently and read as "sticky sessions do not work".
func (p ProxyConfig) Validate() error {
	for _, code := range p.RetryOnStatus {
		if code < 400 || code > 599 {
			return fmt.Errorf("retry_on_status: %d is not a 4xx/5xx status code (only backend refusal codes may trigger endpoint failover)", code)
		}
	}
	if err := p.LoadProbe.Validate(); err != nil {
		return err
	}
	return nil
}

// LoadProbeConfig configures the one round of occupancy probes the gateway
// fires when a NEW conversation needs a node (a sticky miss). It is not a
// poller: nothing runs on a timer, and conversations already pinned to a node
// never trigger a probe (sticky.go returns before the balancer runs).
//
// The measured cost that sets these defaults: radiance answers /health in
// ~1.0 ms with a 63-byte body, /metrics in ~1.8 ms with a 34 KB body, on the
// live LAN (2026-11-03, also while 4 generations were mid-flight: 1.1-2.2 ms).
// Timeout is therefore ~250x the observed cost and only pays out when an
// engine is wedged.
type LoadProbeConfig struct {
	// HealthPath is the endpoint path probed first (default "/health").
	HealthPath string `yaml:"health_path"`
	// ActiveField is the JSON number in that response counting admitted
	// requests (default "in_flight": radiance's field). When the path or field
	// is absent the probe falls back to the endpoint's /metrics gauges via the
	// runtime dialect, and finally to the gateway's own connection count.
	ActiveField string `yaml:"active_field"`
	// Timeout bounds ONE endpoint probe. An endpoint that does not answer
	// inside it is reported as unknown and ranks on the gateway's own live
	// connection count, not on a fabricated zero.
	Timeout time.Duration `yaml:"timeout"`
	// FanOutBudget bounds the whole parallel round. It must be >= Timeout
	// (a budget below the per-probe timeout would cancel every probe while it
	// was still within its own allowance). Keep it small: this is added to the
	// first request of a new conversation.
	FanOutBudget time.Duration `yaml:"fan_out_budget"`
	// Enabled is the master switch: false = no probe round is ever issued.
	Enabled bool `yaml:"enabled"`
}

// Validate rejects a load_probe configuration that cannot do its job. Boot
// error, not a request-time no-op (same precedent as sticky_sessions
// key_sources and retry_on_status: a silently inert knob reads as "the feature
// is broken" in the field).
func (l LoadProbeConfig) Validate() error {
	if !l.Enabled {
		return nil
	}
	if l.Timeout <= 0 {
		return errors.New("load_probe.timeout must be > 0 when load_probe.enabled (a zero timeout cancels every probe before it is sent)")
	}
	if l.FanOutBudget > 0 && l.FanOutBudget < l.Timeout {
		return fmt.Errorf("load_probe.fan_out_budget (%s) must be >= load_probe.timeout (%s): the round cannot end before its own probes are allowed to finish", l.FanOutBudget, l.Timeout)
	}
	if l.HealthPath != "" && l.HealthPath[0] != '/' {
		return fmt.Errorf("load_probe.health_path must start with '/' (got %q)", l.HealthPath)
	}
	if l.ActiveField == "" {
		return errors.New("load_probe.active_field must not be empty when load_probe.enabled")
	}
	return nil
}

// DiscoveryConfig holds service discovery configuration
type DiscoveryConfig struct {
	Type            string                `yaml:"type"` // Only "static" is implemented
	Static          StaticDiscoveryConfig `yaml:"static"`
	RefreshInterval time.Duration         `yaml:"refresh_interval"`
	ModelDiscovery  ModelDiscoveryConfig  `yaml:"model_discovery"`
}

// ModelDiscoveryConfig holds model discvery specific settings
type ModelDiscoveryConfig struct {
	Enabled           bool          `yaml:"enabled"`
	Interval          time.Duration `yaml:"interval"`
	Timeout           time.Duration `yaml:"timeout"`
	ConcurrentWorkers int           `yaml:"concurrent_workers"`
	RetryAttempts     int           `yaml:"retry_attempts"`
	RetryBackoff      time.Duration `yaml:"retry_backoff"`
}

// StaticDiscoveryConfig holds static endpoint configuration
type StaticDiscoveryConfig struct {
	Endpoints []EndpointConfig `yaml:"endpoints"`
}

// AuthConfig holds per-endpoint outbound authentication configuration.
// Inline credential and _file variants are mutually exclusive; validation
// (fatal startup error on conflict) is enforced in P3.
type AuthConfig struct {
	// header overrides the default header name for api_key auth (default X-Api-Key).
	Header       string `yaml:"header,omitempty"`
	Token        string `yaml:"token,omitempty"`
	TokenFile    string `yaml:"token_file,omitempty"`
	Key          string `yaml:"key,omitempty"`
	KeyFile      string `yaml:"key_file,omitempty"`
	Username     string `yaml:"username,omitempty"`
	UsernameFile string `yaml:"username_file,omitempty"`
	Password     string `yaml:"password,omitempty"`
	PasswordFile string `yaml:"password_file,omitempty"`
	Type         string `yaml:"type,omitempty"`
}

// RuntimeMetricsConfig opts an endpoint into Prometheus exposition sampling
// of its own inference engine.
type RuntimeMetricsConfig struct {
	// Kind pins the metric dialect ("vllm", "llamacpp", "radiance") for
	// endpoints whose type alone does not identify it, e.g. a radiance
	// backend registered as openai-compatible. Omit only when the type
	// identifies the backend; there is no name heuristic - an endpoint
	// whose type resolves to no known kind is tracked but not sampled.
	Kind string `yaml:"kind,omitempty"`
	// Path overrides the metrics scrape target path (default "/metrics").
	// An absolute URL is honoured too, for engines serving metrics on a
	// separate port.
	Path     string        `yaml:"path,omitempty"`
	Interval time.Duration `yaml:"interval"`
	Timeout  time.Duration `yaml:"timeout"`
	Enabled  bool          `yaml:"enabled"`
}

// EndpointConfig holds configuration for an AI inference endpoint.
type EndpointConfig struct {
	ModelFilter *domain.FilterConfig `yaml:"model_filter,omitempty"`
	Auth        *AuthConfig          `yaml:"auth,omitempty"`
	Headers     map[string]string    `yaml:"headers,omitempty"`
	// Priority uses a pointer so nil means "omitted in config" rather than explicitly zero.
	// This lets applyEndpointDefaults distinguish "user set 0" from "user said nothing",
	// since 0 is a valid, lower-than-default priority value.
	Priority       *int                  `yaml:"priority"`
	RuntimeMetrics *RuntimeMetricsConfig `yaml:"runtime_metrics,omitempty"`
	// BusyQueueDepth overrides proxy.busy_queue_depth for THIS endpoint only:
	// Busy grading threshold on the engine's admitted-request count
	// (processing + queued). Unset = inherit the global (default 8);
	// 0 = this host is never graded Busy. Negative is a boot error.
	BusyQueueDepth *int          `yaml:"busy_queue_depth,omitempty"`
	URL            string        `yaml:"url"`
	Name           string        `yaml:"name"`
	Type           string        `yaml:"type"`
	HealthCheckURL string        `yaml:"health_check_url"`
	ModelURL       string        `yaml:"model_url"`
	CheckInterval  time.Duration `yaml:"check_interval"`
	CheckTimeout   time.Duration `yaml:"check_timeout"`
	// DisableCircuitBreaker excludes THIS endpoint from the request-path
	// circuit breaker: failures are still counted in stats, but requests are
	// never refused with "circuit breaker open". Intended for endpoints that
	// share a failure domain with bursty low-timeout clients (e.g. NPU models
	// queued behind a batch-1 engine on the same port). Default false.
	DisableCircuitBreaker bool `yaml:"disable_circuit_breaker,omitempty"`
	PreservePath          bool `yaml:"preserve_path"`
}

// LoggingConfig holds logging configuration
type LoggingConfig struct {
	Level  string `yaml:"level"`
	Format string `yaml:"format"`
	Output string `yaml:"output"`
}

// EngineeringConfig holds development/debugging configuration
type EngineeringConfig struct {
	ShowNerdStats bool `yaml:"show_nerdstats"`
}

// ModelRegistryConfig holds model registry configuration
type ModelRegistryConfig struct {
	Type            string               `yaml:"type"`
	RoutingStrategy ModelRoutingStrategy `yaml:"routing_strategy"`
	Unification     UnificationConfig    `yaml:"unification"`
	EnableUnifier   bool                 `yaml:"enable_unifier"`
}

// ModelRoutingStrategy configures how models are routed when not all endpoints have them
type ModelRoutingStrategy struct {
	Type    string                      `yaml:"type"` // strict, optimistic, discovery
	Options ModelRoutingStrategyOptions `yaml:"options"`
}

// ModelRoutingStrategyOptions holds routing strategy configuration
type ModelRoutingStrategyOptions struct {
	FallbackBehavior       string        `yaml:"fallback_behavior"` // compatible_only, none, all
	DiscoveryTimeout       time.Duration `yaml:"discovery_timeout"`
	DiscoveryRefreshOnMiss bool          `yaml:"discovery_refresh_on_miss"`
}

// UnificationConfig holds model unification configuration. Kept to only the
// fields NewUnifiedMemoryModelRegistry actually consumes - Enabled, CacheTTL,
// CustomRules and FamilyOverrides used to exist here too but were parsed and
// silently ignored, so accepted configuration had no runtime effect. Removed
// rather than left as a trap for the next field added here.
type UnificationConfig struct {
	StaleThreshold  time.Duration `yaml:"stale_threshold"`
	CleanupInterval time.Duration `yaml:"cleanup_interval"`
}

// TranslatorsConfig holds translator-specific configuration
type TranslatorsConfig struct {
	Anthropic AnthropicTranslatorConfig `yaml:"anthropic"`
}

// Validate validates all translator configurations
// Provides defence-in-depth by ensuring all translator configs are valid
func (c *TranslatorsConfig) Validate() error {
	if err := c.Anthropic.Validate(); err != nil {
		return fmt.Errorf("anthropic translator config invalid: %w", err)
	}
	return nil
}

// MaxAnthropicMessageSize is the maximum allowed message size for Anthropic API requests (100 MiB)
const MaxAnthropicMessageSize = 100 << 20

// AnthropicTranslatorConfig holds configuration for the Anthropic translator
type AnthropicTranslatorConfig struct {
	Inspector      InspectorConfig `yaml:"inspector"`
	MaxMessageSize int64           `yaml:"max_message_size"`
	Enabled        bool            `yaml:"enabled"`

	// PassthroughEnabled controls whether requests can be forwarded directly
	// to backends that natively support the Anthropic Messages API, bypassing
	// the Anthropic-to-OpenAI translation pipeline (olla v0.0.23+).
	PassthroughEnabled bool `yaml:"passthrough_enabled"`
}

// InspectorConfig holds configuration for request/response inspection
type InspectorConfig struct {
	OutputDir     string `yaml:"output_dir"`
	SessionHeader string `yaml:"session_header"`
	Enabled       bool   `yaml:"enabled"`
}

// validHTTPHeaderPattern matches valid HTTP header names per RFC 7230
// Header names must be tokens (alphanumeric and !#$%&'*+-.^_`|~)
var validHTTPHeaderPattern = regexp.MustCompile(`^[A-Za-z0-9!#$%&'*+\-.^_` + "`" + `|~]+$`)

// validateOutputPath checks if a path is dangerous system path
// Prevents writing to critical system directories
func validateOutputPath(cleanPath string) error {
	// Convert to absolute path for checking
	absPath, err := filepath.Abs(cleanPath)
	if err != nil {
		return fmt.Errorf("invalid output_dir path: %w", err)
	}

	// Normalize for case-insensitive comparison on Windows
	absPathLower := strings.ToLower(absPath)
	cleanPathLower := strings.ToLower(cleanPath)

	// Unix-specific dangerous paths (only check on Unix-like systems)
	unixDangerousPaths := []string{
		"/etc",
		"/var",
		"/usr",
		"/bin",
		"/sbin",
		"/boot",
		"/sys",
		"/proc",
		"/dev",
		"/root",
	}

	// Windows-specific dangerous paths
	windowsDangerousPaths := []string{
		"c:\\windows",
		"c:\\program files",
		"c:\\program files (x86)",
	}

	// Universal dangerous paths (root directories)
	universalDangerousPaths := []string{
		"/",
		"\\",
		"c:\\",
	}

	// Check universal dangerous paths
	for _, dangerous := range universalDangerousPaths {
		dangerousLower := strings.ToLower(dangerous)
		if cleanPathLower == dangerousLower || absPathLower == dangerousLower {
			return fmt.Errorf("output_dir cannot be set to dangerous system path: %s", cleanPath)
		}
	}

	// Check Unix paths only if the path starts with / (Unix-style)
	if strings.HasPrefix(cleanPath, "/") {
		for _, dangerous := range unixDangerousPaths {
			dangerousWithSep := dangerous + "/"
			if cleanPath == dangerous || strings.HasPrefix(cleanPath, dangerousWithSep) {
				return fmt.Errorf("output_dir cannot be set to dangerous system path: %s", cleanPath)
			}
			// Also check absolute path
			if absPath == dangerous || strings.HasPrefix(absPath, dangerousWithSep) {
				return fmt.Errorf("output_dir resolves to dangerous system path: %s", absPath)
			}
		}
	}

	// Check Windows paths
	// Normalise both clean and absolute paths to Windows-style separators for matching
	cleanWin := strings.ReplaceAll(cleanPathLower, "/", "\\")
	absWin := strings.ReplaceAll(absPathLower, "/", "\\")
	for _, dangerous := range windowsDangerousPaths {
		dangerousLower := strings.ToLower(dangerous)
		dangerousWithSep := dangerousLower + "\\"
		if cleanWin == dangerousLower || strings.HasPrefix(cleanWin, dangerousWithSep) ||
			absWin == dangerousLower || strings.HasPrefix(absWin, dangerousWithSep) {
			return fmt.Errorf("output_dir cannot be set to dangerous system path: %s", cleanPath)
		}
	}

	return nil
}

// Validate validates the inspector configuration
// Prevents dangerous output paths and ensures session header is valid
func (c *InspectorConfig) Validate() error {
	if !c.Enabled {
		return nil // Skip validation if disabled
	}

	// Validate output directory is not a dangerous path
	if c.OutputDir == "" {
		// Set sensible default
		c.OutputDir = "./inspector-logs"
	} else {
		// Clean the path to normalize it
		cleanPath := filepath.Clean(c.OutputDir)

		// Check for dangerous paths based on platform
		if err := validateOutputPath(cleanPath); err != nil {
			return err
		}

		c.OutputDir = cleanPath
	}

	// Validate session header is a valid HTTP header name
	if c.SessionHeader == "" {
		// Set default
		c.SessionHeader = "X-Session-ID"
	} else {
		// Remove any whitespace
		c.SessionHeader = strings.TrimSpace(c.SessionHeader)

		// Validate against HTTP header name rules (RFC 7230)
		if !validHTTPHeaderPattern.MatchString(c.SessionHeader) {
			return fmt.Errorf("session_header contains invalid characters (must be valid HTTP header name): %s", c.SessionHeader)
		}

		// Additional checks for common mistakes
		if strings.Contains(c.SessionHeader, " ") {
			return fmt.Errorf("session_header cannot contain spaces: %s", c.SessionHeader)
		}
		if strings.Contains(c.SessionHeader, ":") {
			return fmt.Errorf("session_header cannot contain colons: %s", c.SessionHeader)
		}
	}

	return nil
}

// Validate validates the Anthropic translator configuration
// Ensures message size is within safe bounds to prevent DoS and API errors
func (c *AnthropicTranslatorConfig) Validate() error {
	if c.MaxMessageSize < 0 {
		return fmt.Errorf("max_message_size must be non-negative, got %d", c.MaxMessageSize)
	}
	if c.MaxMessageSize > MaxAnthropicMessageSize {
		return fmt.Errorf("max_message_size exceeds 100 MiB safety limit, got %d", c.MaxMessageSize)
	}

	// Validate inspector configuration
	if err := c.Inspector.Validate(); err != nil {
		return fmt.Errorf("inspector config invalid: %w", err)
	}

	return nil
}

// ValidateModelAliases validates the model alias configuration.
// Returns an error for invalid configurations that would cause runtime failures.
// Logs warnings for non-fatal issues like duplicate model names.
func (c *Config) ValidateModelAliases() error {
	if len(c.ModelAliases) == 0 {
		return nil // no aliases configured, nothing to validate
	}

	for aliasName, actualModels := range c.ModelAliases {
		// Empty alias name
		if aliasName == "" {
			return errors.New("model alias name cannot be empty")
		}

		// Whitespace in alias name
		if strings.TrimSpace(aliasName) != aliasName {
			return fmt.Errorf("model alias %q contains leading/trailing whitespace", aliasName)
		}

		// Empty model list
		if len(actualModels) == 0 {
			return fmt.Errorf("model alias %q has no actual models configured", aliasName)
		}

		// Check each model name in the list
		seen := make(map[string]bool)
		for i, modelName := range actualModels {
			if modelName == "" {
				return fmt.Errorf("model alias %q has empty model name at position %d", aliasName, i)
			}

			// Duplicate model names (warning, not a fatal error)
			if seen[modelName] {
				slog.Warn("Duplicate model name in alias configuration",
					"alias", aliasName,
					"model", modelName)
			}
			seen[modelName] = true
		}
	}

	return nil
}

// HealthConfig controls how the overall system status shown on the dashboard
// is computed. Two independent modes exist:
//
//   - "host" (default): the status is derived from the endpoint fleet, the
//     historical behaviour. A healthy ratio of endpoints plus the proxy-wide
//     success rate decide the verdict.
//   - "model": the status is derived from a configured list of models/aliases
//     (Models). Every model in the list must be healthy for the system to be
//     healthy; a partial list is degraded; none healthy is critical.
//
// SuccessRate holds the success-rate thresholds applied in both modes. The
// defaults (90/95) reproduce the historical hard-coded behaviour, so a
// no-config startup is unchanged.
type HealthConfig struct {
	Mode        string                `yaml:"mode"`
	Models      []string              `yaml:"models"`
	SuccessRate SuccessRateThresholds `yaml:"success_rate"`
}

// SuccessRateThresholds are the proxy/model success-rate percentages below
// which the verdict escalates. critical_below is the stricter (lower) bound:
// a success rate below it forces "critical"; a rate between it and
// degraded_below forces "degraded".
type SuccessRateThresholds struct {
	CriticalBelow float64 `yaml:"critical_below"`
	DegradedBelow float64 `yaml:"degraded_below"`
}

// Validate checks the health configuration for values that would be a startup
// error rather than a runtime surprise. An invalid mode is a config bug and
// fails loudly; an empty model list is deliberately allowed because models
// legitimately appear and disappear at runtime (the evaluator falls back to
// host mode at compute time in that case).
//
// The success-rate thresholds are optional: when both are zero the standard
// defaults (90/95) apply, so a config that omits them - or a hand-built config
// that never sets them - still validates. When they are set, both must be in
// (0, 100] and critical_below must not exceed degraded_below.
func (c *HealthConfig) Validate() error {
	switch c.Mode {
	case HealthModeHost, HealthModeModel:
		// valid
	case "":
		// Absent mode: DefaultConfig supplies "host". Tolerate an empty
		// value here so a config that omits the whole health block still
		// loads; the evaluator treats an empty mode as host.
	default:
		return fmt.Errorf("health.mode must be \"host\" or \"model\", got %q", c.Mode)
	}

	for i, name := range c.Models {
		if name == "" {
			return fmt.Errorf("health.models has an empty entry at position %d", i)
		}
		if strings.TrimSpace(name) != name {
			return fmt.Errorf("health.models entry %q contains leading/trailing whitespace", name)
		}
	}

	critical, degraded := c.SuccessRate.CriticalBelow, c.SuccessRate.DegradedBelow
	switch {
	case critical == 0 && degraded == 0:
		// Unset: the standard defaults apply.
	case critical == 0 || degraded == 0:
		return errors.New("health.success_rate: critical_below and degraded_below must both be set or both left empty")
	case critical <= 0 || critical > 100:
		return fmt.Errorf("health.success_rate.critical_below must be between 0 and 100, got %g", critical)
	case degraded <= 0 || degraded > 100:
		return fmt.Errorf("health.success_rate.degraded_below must be between 0 and 100, got %g", degraded)
	case critical > degraded:
		return fmt.Errorf("health.success_rate.critical_below (%g) must not exceed degraded_below (%g)", critical, degraded)
	}

	return nil
}

// ValidateModelCapabilities boot-validates model_capabilities declarations:
// a typo must not silently ship a blind endpoint (precedent:
// StickySessions.Validate). The valid-name set must stay in lockstep with
// discovery.canonicalCapabilityFlags (pinned by a unit test).
func (c *Config) ValidateModelCapabilities() error {
	valid := map[string]bool{"vision": true, "audio-transcription": true, "audio-speech": true}
	for modelID, caps := range c.ModelCapabilities {
		if modelID == "" {
			return errors.New("model_capabilities: empty model id")
		}
		if len(caps) == 0 {
			return fmt.Errorf("model_capabilities %q: empty capability list", modelID)
		}
		for _, capName := range caps {
			if !valid[capName] {
				return fmt.Errorf("model_capabilities %q: unknown capability %q (valid: vision, audio-transcription, audio-speech)", modelID, capName)
			}
		}
	}
	return nil
}
