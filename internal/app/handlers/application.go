package handlers

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/thushan/olla/internal/adapter/balancer"
	"github.com/thushan/olla/internal/adapter/converter"
	"github.com/thushan/olla/internal/adapter/inspector"
	"github.com/thushan/olla/internal/adapter/registry"
	"github.com/thushan/olla/internal/adapter/registry/profile"
	"github.com/thushan/olla/internal/adapter/security"
	"github.com/thushan/olla/internal/adapter/translator"
	"github.com/thushan/olla/internal/adapter/translator/anthropic"
	"github.com/thushan/olla/internal/app/handlers/health"
	"github.com/thushan/olla/internal/app/middleware"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
	"github.com/thushan/olla/internal/logger"
	"github.com/thushan/olla/internal/router"
)

// SecurityAdapters provides middleware for security chain
type SecurityAdapters struct {
	securityChain    *ports.SecurityChain
	securityAdapters *security.Adapters // nil when security is not configured
	logger           logger.StyledLogger
	throttles        *logger.ThrottleSet // nil in tests; collects the request-log throttles

	// requestLog is built once and shared by every route: the route registry asks for the
	// chain per route, and a middleware built per route would hold its own rejection
	// throttle, so a client would get one sampled line per route per window rather than one.
	requestLog     func(http.Handler) http.Handler
	requestLogOnce sync.Once
}

func (s *SecurityAdapters) loggingMiddleware() func(http.Handler) http.Handler {
	s.requestLogOnce.Do(func() {
		s.requestLog = middleware.NewCombinedLoggingMiddleware(s.logger, s.throttles)
	})
	return s.requestLog
}

// CreateChainMiddleware creates middleware that applies the full security chain with enhanced logging.
// When concrete security adapters are available (production path), we delegate to them so that
// per-validator status codes (429 rate-limit, 413 body-too-large) are preserved. The abstract
// securityChain path is kept as a fallback for test contexts where only the chain is wired.
func (s *SecurityAdapters) CreateChainMiddleware(reject security.RejectFunc) func(http.Handler) http.Handler {
	return s.chain(reject, func(a *security.Adapters) func(http.Handler) http.Handler {
		return a.CreateChainMiddleware(reject)
	})
}

// CreateTranslatorChainMiddleware is CreateChainMiddleware for translator routes, which buffer
// their bodies and so take the buffering size variant. Rejections are written through reject
// in the translator's own error format; nil keeps the plain-text responses. bodyLimit is the
// translator's request cap, which bounds how much of a chunked body is buffered.
func (s *SecurityAdapters) CreateTranslatorChainMiddleware(reject security.RejectFunc, bodyLimit int64) func(http.Handler) http.Handler {
	return s.chain(reject, func(a *security.Adapters) func(http.Handler) http.Handler {
		return a.CreateTranslatorChainMiddleware(reject, bodyLimit)
	})
}

func (s *SecurityAdapters) chain(reject security.RejectFunc, concrete func(*security.Adapters) func(http.Handler) http.Handler) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		// Wrap with logging so every proxy request is recorded regardless of which
		// security path runs below.
		withAccessLogging := s.loggingMiddleware()(next)

		if s.securityAdapters != nil {
			// Delegate to the concrete adapter chain. It sets the correct status codes
			// (429 + Retry-After/X-RateLimit-* for rate limiting, 413 for oversized
			// bodies) rather than flattening everything to 403.
			concreteChain := concrete(s.securityAdapters)(withAccessLogging)
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				concreteChain.ServeHTTP(w, r)
			})
		}

		// Fallback: abstract chain only (e.g. unit tests that inject securityChain
		// directly without wiring the full security.Adapters).
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if s.securityChain != nil {
				secReq := ports.SecurityRequest{
					ClientID:      r.RemoteAddr,
					Endpoint:      r.URL.Path,
					Method:        r.Method,
					BodySize:      r.ContentLength,
					HeaderSize:    0,
					Headers:       r.Header,
					IsHealthCheck: r.URL.Path == "/internal/health",
				}

				result, err := s.securityChain.Validate(r.Context(), secReq)
				if err != nil || !result.Allowed {
					if reject != nil {
						reject(w, http.StatusForbidden, "Security validation failed")
						return
					}
					http.Error(w, "Security validation failed", http.StatusForbidden)
					return
				}
			}
			withAccessLogging.ServeHTTP(w, r)
		})
	}
}

// CreateRateLimitMiddleware creates middleware that only applies rate limiting with enhanced logging
func (s *SecurityAdapters) CreateRateLimitMiddleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		// Apply enhanced logging for non-proxy routes as well
		return s.loggingMiddleware()(next)
	}
}

// CreateSizeMiddleware returns a middleware that enforces request-size limits on
// non-proxy routes. Delegates to the real security adapter when available; returns
// a pass-through when security is not configured (e.g. in tests).
func (s *SecurityAdapters) CreateSizeMiddleware() func(http.Handler) http.Handler {
	if s.securityAdapters != nil {
		return s.securityAdapters.CreateSizeMiddleware()
	}
	return func(next http.Handler) http.Handler { return next }
}

// Application holds all the dependencies needed for the HTTP handlers
type Application struct {
	Config             *config.Config
	logger             logger.StyledLogger
	proxyService       ports.ProxyService
	statsCollector     ports.StatsCollector
	modelRegistry      domain.ModelRegistry
	discoveryService   ports.DiscoveryService
	repository         domain.EndpointRepository
	inspectorChain     *inspector.Chain
	pathInspector      *inspector.PathInspector
	securityAdapters   *SecurityAdapters
	routeRegistry      *router.RouteRegistry
	converterFactory   *converter.ConverterFactory
	profileFactory     profile.ProfileFactory
	profileLookup      translator.ProfileLookup
	translatorRegistry *translator.Registry
	// stickyStatsFn is non-nil when sticky sessions are enabled. Stored as a
	// closure so the handler layer does not need to import the balancer package.
	stickyStatsFn func() *balancer.StickyStats
	aliasResolver *registry.AliasResolver
	rejectLog     *rejectLogs
	// throttles holds every rejection-log throttle the application created, so shutdown
	// can report the tail of a flood that stopped just before it.
	throttles *logger.ThrottleSet
	// runtimeMetrics serves the engine-runtime tiles of the dashboard and
	// the Prometheus re-export. It deliberately lives at the handler
	// boundary: dashboard and Prometheus callers share one cached view, and
	// no browser ever needs network access to a backend directly. Backed by
	// the in-process sampler or, with metrics_source.mode=influx, by the
	// ollametrics InfluxDB reader.
	runtimeMetrics runtimeMetricsProvider
	// evaluator computes the overall system status for /internal/status. It is
	// built from the health config (host or model mode) so the handler stays a
	// thin dispatcher over the verdict.
	evaluator health.Evaluator
	// stickyStatsFn is non-nil when sticky sessions are enabled. Stored as a
	// closure so the handler layer does not need to import the balancer package.
	// observe serves power/cost/GPU data for the dashboard; non-nil only
	// in influx mode (only that backend holds the data).
	observe       *observeCollector
	server        *http.Server
	errCh         chan error
	StartTime     time.Time
	requestsRings map[string][]requestsRingSample
	// capabilityWarned suppresses repeated "No models found with required
	// capabilities" warnings. The strict pre-filter verdict is a static
	// property of registry metadata, so per-request repeats are pure noise
	// (239 WARN/30min measured on the live fleet 2026-10-16). First
	// occurrence per model+capabilities key logs; later ones are silent.
	capabilityWarned sync.Map
	// metricsSourceMode is the EFFECTIVE metrics backend (influx intent can
	// fall back to sampler at boot); surfaced through config.json so the UI
	// never advertises influx sections the process is not serving.
	metricsSourceMode string
	// requestsRings powers the Endpoints table's windowed Requests column:
	// endpoint URL -> the {at, totalRequests} samples of the last
	// requestsWindow, appended on every /internal/status/endpoints
	// poll (the ~10s dashboard cycle) where the collector stats are read.
	// The served number is the counter DELTA over the window; a counter
	// decrease is a process restart (repo convention: countersReset /
	// Flux difference(nonNegative:true)), and a window crossing one serves
	// ABSENT - never a clamped number.
	requestsRingsMu sync.Mutex
}

// NewApplication creates a new Application instance with all required dependencies
func NewApplication(
	ctx context.Context,
	cfg *config.Config,
	proxyService ports.ProxyService,
	statsCollector ports.StatsCollector,
	modelRegistry domain.ModelRegistry,
	discoveryService ports.DiscoveryService,
	repository domain.EndpointRepository,
	securityChain *ports.SecurityChain,
	logger logger.StyledLogger,
) (*Application, error) {
	// Create inspector chain
	profileFactory, err := profile.NewFactoryWithDefaults()
	if err != nil {
		// Try to create factory with empty profile dir (uses built-in profiles)
		profileFactory, err = profile.NewFactory("")
		if err != nil {
			logger.Error("Failed to create profile factory", "error", err)
			return nil, fmt.Errorf("cannot initialize profile factory: %w", err)
		}
		logger.Warn("Failed to load profile configurations, using built-in profiles", "error", err)
	}
	inspectorFactory := inspector.NewFactory(profileFactory, logger)
	inspectorChain := inspectorFactory.CreateChain()
	// Add path inspector
	pathInspector := inspectorFactory.CreatePathInspector()
	inspectorChain.AddInspector(pathInspector)
	// Create alias resolver for model name aliasing (nil if no aliases configured)
	aliasResolver := registry.NewAliasResolverWithUnification(cfg.ModelAliases, logger, cfg.ModelRegistry.EnableUnifier)
	if aliasResolver != nil {
		logger.Info("Model aliases configured", "alias_count", len(cfg.ModelAliases))
	}

	// Add body inspector for model extraction
	bodyInspector, err := inspectorFactory.CreateBodyInspector()
	if err != nil {
		return nil, fmt.Errorf("failed to create body inspector: %w", err)
	}
	if aliasResolver != nil && cfg.ModelRegistry.EnableUnifier {
		bodyInspector.SetModelNameCasePreserver(aliasResolver.PreserveModelNameCase)
	}
	inspectorChain.AddInspector(bodyInspector)

	// Create security adapters
	throttles := newThrottleSet()
	securityAdapters := &SecurityAdapters{
		securityChain: securityChain,
		logger:        logger,
		throttles:     throttles,
	}

	// Create route registry
	routeRegistry := router.NewRouteRegistry(logger)

	// Create HTTP server
	server := &http.Server{
		Addr:         cfg.Server.GetAddress(),
		ReadTimeout:  cfg.Server.ReadTimeout,
		WriteTimeout: cfg.Server.WriteTimeout,
		IdleTimeout:  cfg.Server.IdleTimeout,
	}

	// translator registry avoids bloating app struct
	translatorRegistry := translator.NewRegistry(logger)

	// Register Anthropic translator if enabled
	if cfg.Translators.Anthropic.Enabled {
		// Validate configuration before registering
		if err := cfg.Translators.Anthropic.Validate(); err != nil {
			logger.Error("Invalid Anthropic translator configuration", "error", err)
			return nil, fmt.Errorf("invalid Anthropic translator config: %w", err)
		}

		anthropicTranslator, err := anthropic.NewTranslator(logger, cfg.Translators.Anthropic)
		if err != nil {
			return nil, fmt.Errorf("failed to create Anthropic translator: %w", err)
		}
		translatorRegistry.Register("anthropic", anthropicTranslator)

		logger.Info("Registered Anthropic translator",
			"max_message_size", cfg.Translators.Anthropic.MaxMessageSize)
	} else {
		logger.Info("Anthropic translator disabled via configuration")
	}

	// Use profile factory directly as it implements the ProfileLookup interface
	// The Factory.GetAnthropicSupport method provides the required functionality
	profileLookup := profileFactory

	app := &Application{
		Config:             cfg,
		logger:             logger,
		proxyService:       proxyService,
		statsCollector:     statsCollector,
		modelRegistry:      modelRegistry,
		discoveryService:   discoveryService,
		repository:         repository,
		inspectorChain:     inspectorChain,
		pathInspector:      pathInspector,
		securityAdapters:   securityAdapters,
		routeRegistry:      routeRegistry,
		profileFactory:     profileFactory,
		profileLookup:      profileLookup,
		converterFactory:   converter.NewConverterFactory(),
		translatorRegistry: translatorRegistry,
		aliasResolver:      aliasResolver,
		rejectLog:          newRejectLogs(logger, throttles),
		throttles:          throttles,
		evaluator:          health.NewEvaluator(&cfg.Health),
		server:             server,
		errCh:              make(chan error, 1),
		StartTime:          time.Now(),
	}
	app.runtimeMetrics, app.observe, app.metricsSourceMode = newRuntimeMetricsSource(ctx, cfg, repository, logger)
	return app, nil
}

// GetRouteRegistry returns the route registry for wiring up routes
func (a *Application) GetRouteRegistry() *router.RouteRegistry {
	return a.routeRegistry
}

// GetSecurityAdapters returns the security adapters for middleware
func (a *Application) GetSecurityAdapters() *SecurityAdapters {
	return a.securityAdapters
}

// FlushRejectLogs writes the pending "repeats suppressed" summaries of the handler,
// dashboard and request-log throttles. HTTPService calls it after the listener has
// drained, so rejections that arrived during shutdown are counted.
func (a *Application) FlushRejectLogs() {
	a.throttles.Flush()
}

// GetServer returns the HTTP server instance
func (a *Application) GetServer() *http.Server {
	return a.server
}

// get translator registry for handlers/routes
func (a *Application) GetTranslatorRegistry() *translator.Registry {
	return a.translatorRegistry
}

// GetProfileLookup returns the profile lookup adapter for accessing backend profiles
func (a *Application) GetProfileLookup() translator.ProfileLookup {
	return a.profileLookup
}

// SetStickyStatsFn wires in the sticky session stats provider after construction.
// Called by HTTPService when sticky sessions are enabled.
func (a *Application) SetStickyStatsFn(fn func() *balancer.StickyStats) {
	a.stickyStatsFn = fn
}

// SetSecurityAdapters wires the real security.Adapters into the handlers-layer
// SecurityAdapters so non-proxy routes gain size validation. Called by HTTPService
// after the SecurityService has finished initialising.
func (a *Application) SetSecurityAdapters(adapters *security.Adapters) {
	if a.securityAdapters != nil {
		a.securityAdapters.securityAdapters = adapters
	}
}

func (a *Application) RegisterRoutes() {
	a.registerRoutes()
}
