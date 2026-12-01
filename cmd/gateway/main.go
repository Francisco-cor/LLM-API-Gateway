package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Francisco-cor/LLM-API-Gateway/internal/admin"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/auth"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/budget"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/cache"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/capability"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/config"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/controlplane"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/idempotency"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/ledger"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/logger"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/metrics"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/pricing"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/provider"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/proxy"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/ratelimit"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/redisstore"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/resilience"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/tracing"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/version"
)

func main() {
	configPath := flag.String("config", "config.yaml", "path to config file")
	strictFlag := flag.Bool("strict", false, "apply strict production validation (also enabled by GATEWAY_ENV=prod)")
	showVersion := flag.Bool("version", false, "print the build version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Printf("llm-api-gateway %s\n", version.String())
		return
	}

	strictMode := *strictFlag || strings.EqualFold(os.Getenv("GATEWAY_ENV"), "prod")

	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "load config: %v\n", err)
		os.Exit(1)
	}
	if strictMode {
		if err := cfg.ValidateStrict(); err != nil {
			fmt.Fprintf(os.Stderr, "strict config validation: %v\n", err)
			os.Exit(1)
		}
	}

	log, logCtl := logger.NewControlled(cfg.Logging.Level, cfg.Logging.Format)
	log.Info("gateway starting", "version", version.Version, "commit", version.Commit)

	// tracing init (Fase 5) — noop if OTEL env not set
	shutdownTracing, tracingErr := tracing.Init("llm-api-gateway")
	if tracingErr != nil {
		log.Warn("tracing init failed; continuing with local tracing", "error", tracingErr)
	}
	if shutdownTracing != nil {
		defer func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = shutdownTracing(ctx)
		}()
	}

	// Usage ledger (append-only, asynchronous). It is wired before handlers so
	// the first request can already be recorded. Setup failure is fatal: a
	// money/audit path must not silently run without its store.
	var ledgerWriter *ledger.Writer
	var ledgerSink *ledger.PostgresSink
	if cfg.Ledger.Enabled {
		ledgerCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		var ledgerErr error
		ledgerSink, ledgerErr = ledger.OpenPostgres(ledgerCtx, cfg.Ledger.PostgresURL)
		if ledgerErr == nil {
			ledgerErr = ledgerSink.Migrate(ledgerCtx)
		}
		cancel()
		if ledgerErr != nil {
			log.Error("usage ledger setup failed", "error", ledgerErr)
			os.Exit(1)
		}
		ledgerWriter = ledger.NewWriter(ledgerSink, log, ledger.Options{
			QueueSize:     cfg.Ledger.QueueSize,
			BatchSize:     cfg.Ledger.BatchSize,
			FlushInterval: cfg.Ledger.FlushInterval,
			WriteTimeout:  cfg.Ledger.WriteTimeout,
			MaxAttempts:   cfg.Ledger.MaxAttempts,
			RetryDelay:    cfg.Ledger.RetryDelay,
		})
		defer func() {
			shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer shutdownCancel()
			if err := ledgerWriter.Close(shutdownCtx); err != nil {
				log.Warn("usage ledger shutdown incomplete", "error", err)
			}
			ledgerSink.Close()
		}()
		log.Info("usage ledger enabled", "queue_size", cfg.Ledger.QueueSize, "batch_size", cfg.Ledger.BatchSize)
	}

	providers, err := buildProviders(cfg, log)
	if err != nil {
		log.Error("provider setup failed", "error", err)
		os.Exit(1)
	}

	// auto-discovery (Fase 8): if provider models empty, fetch upstream
	providers = discoverModels(cfg, providers, log)

	// build weighted routing map for Fase 8
	weighted := buildWeighted(cfg, providers, log)
	capabilities := buildCapabilityTables(cfg)
	var registry *proxy.Registry
	if len(weighted) > 0 {
		registry = proxy.NewRegistryWithCapabilities(providers, cfg.ModelAliases, weighted, capabilities)
	} else {
		registry = proxy.NewRegistryWithCapabilities(providers, cfg.ModelAliases, nil, capabilities)
	}
	registry.SetRandSeed(time.Now().UnixNano())
	// Redis is shared by rate-limit, budget, and cache. Its manager can swap
	// connections during a config reload while waiting for active operations.
	redisStore := redisstore.New()
	// appliedRedisURL tracks the last URL that actually connected. Comparing
	// against it (rather than the previous config) makes a failed replacement
	// retry on every later reload instead of being forgotten because the
	// in-memory config already carries the new URL.
	appliedRedisURL := ""
	if err := redisStore.ReplaceURL(cfg.RateLimit.RedisURL); err != nil {
		log.Warn("redis backend unavailable, using local fallbacks", "error", err)
	} else {
		appliedRedisURL = cfg.RateLimit.RedisURL
		if redisStore.URL() != "" {
			log.Info("redis backend enabled")
		}
	}
	limiter := ratelimit.NewRedisWithStore(redisStore, cfg.RateLimit.RequestsPerMinute, cfg.RateLimit.Burst)
	defer func() { _ = limiter.Close() }()
	defer func() { _ = redisStore.Close() }()
	authStore := auth.NewWithPepper(cfg.Auth.Keys, cfg.Auth.KeyPepper)

	// Persistent control plane: tenants and API keys live in Postgres. The
	// data plane only holds this credential snapshot; replicas poll the
	// revision counter so a revocation propagates without a restart.
	var controlPlane *controlplane.Service
	if cfg.ControlPlane.Enabled {
		startupCtx, startupCancel := context.WithTimeout(context.Background(), 15*time.Second)
		var cpErr error
		controlPlane, cpErr = controlplane.Open(startupCtx, cfg.ControlPlane.PostgresURL, log)
		if cpErr == nil {
			cpErr = controlPlane.Migrate(startupCtx)
		}
		startupCancel()
		if cpErr != nil {
			log.Error("control plane setup failed", "error", cpErr)
			os.Exit(1)
		}
		defer controlPlane.Close()

		refreshCredentials := func(ctx context.Context) error {
			credentials, err := controlPlane.Credentials(ctx)
			if err != nil {
				return err
			}
			authStore.ReloadCredentials(credentials)
			metrics.ControlPlaneCredentials.Set(float64(len(credentials)))
			return nil
		}
		initCtx, initCancel := context.WithTimeout(context.Background(), 10*time.Second)
		cpErr = refreshCredentials(initCtx)
		lastRevision, revisionErr := controlPlane.Revision(initCtx)
		initCancel()
		if cpErr != nil {
			log.Error("control plane credential load failed", "error", cpErr)
			os.Exit(1)
		}
		if revisionErr != nil {
			log.Error("control plane revision load failed", "error", revisionErr)
			os.Exit(1)
		}
		metrics.ControlPlaneRevision.Set(float64(lastRevision))
		controlPlane.SetKeysChanged(func(ctx context.Context) {
			if err := refreshCredentials(ctx); err != nil {
				log.Warn("control plane immediate credential refresh failed; poll will retry", "error", err)
			}
		})
		if !cfg.Auth.Enabled {
			log.Warn("control plane is enabled but auth.enabled is false; database keys are loaded but authentication is bypassed")
		}
		controlPlaneCtx, controlPlaneCancel := context.WithCancel(context.Background())
		defer controlPlaneCancel()
		go func() {
			ticker := time.NewTicker(cfg.ControlPlane.ReloadInterval)
			defer ticker.Stop()
			lastPollError := ""
			for {
				select {
				case <-controlPlaneCtx.Done():
					return
				case <-ticker.C:
					revision, err := controlPlane.Revision(controlPlaneCtx)
					if err != nil {
						if controlPlaneCtx.Err() != nil {
							return
						}
						// Log a changed failure once, not every poll interval.
						if message := err.Error(); message != lastPollError {
							log.Warn("control plane revision poll failed", "error", err)
							lastPollError = message
						}
						continue
					}
					if lastPollError != "" {
						log.Info("control plane revision poll recovered")
						lastPollError = ""
					}
					metrics.ControlPlaneRevision.Set(float64(revision))
					if revision == lastRevision {
						continue
					}
					if err := refreshCredentials(controlPlaneCtx); err != nil {
						log.Warn("control plane credential reload failed", "error", err)
						continue
					}
					lastRevision = revision
					log.Info("control plane credentials reloaded", "revision", revision)
				}
			}
		}()
		log.Info("control plane enabled", "reload_interval", cfg.ControlPlane.ReloadInterval)
	}

	// Budget manager (Fase 6): keep the manager installed while disabled so a
	// config reload can enable limits without replacing request handlers.
	pricingCatalog, err := buildPricingCatalog(cfg)
	if err != nil {
		log.Error("pricing setup failed", "error", err)
		os.Exit(1)
	}
	budgetCfg := cfg.RateLimit.Budget
	budgetOpts := budget.Options{Store: redisStore}
	budgetEnabled := false
	budgetTokens, budgetUSD, budgetCostPerToken := 0, 0.0, 0.0
	if budgetCfg != nil {
		budgetEnabled = budgetCfg.Enabled
		budgetTokens = budgetCfg.MonthlyTokens
		budgetUSD = budgetCfg.MonthlyUSD
		budgetCostPerToken = budgetCfg.CostPerTokenUSD
		budgetOpts.RequireSharedStore = budgetCfg.RequireSharedStore
		budgetOpts.ReservationTTL = budgetCfg.ReservationTTL
	}
	budgetMgr := budget.NewConfiguredWithStoreOptions(budgetEnabled, budgetTokens, budgetUSD, budgetCostPerToken, pricingCatalog, budgetOpts)

	// Periodic ledger-vs-budget reconciliation. It runs off the request path and
	// is deliberately skipped when either side is absent: a disabled budget
	// would make every ledger tenant look like drift.
	if ledgerSink != nil && cfg.Ledger.ReconcileInterval > 0 {
		if !budgetEnabled {
			log.Warn("ledger reconciliation disabled because the budget is not enabled")
		} else {
			reconciler := ledger.NewReconciler(ledgerSink, func(ctx context.Context, tenant string) (ledger.BudgetUsage, error) {
				tokens, usd, err := budgetMgr.UsageSnapshot(tenant)
				return ledger.BudgetUsage{Tokens: tokens, USD: usd}, err
			}, cfg.Ledger.ReconcileThreshold, log)
			reconcileCtx, reconcileCancel := context.WithCancel(context.Background())
			defer reconcileCancel()
			go func() {
				ticker := time.NewTicker(cfg.Ledger.ReconcileInterval)
				defer ticker.Stop()
				for {
					select {
					case <-reconcileCtx.Done():
						return
					case <-ticker.C:
						now := time.Now().UTC()
						monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
						if err := reconciler.Run(reconcileCtx, monthStart, now); err != nil {
							if reconcileCtx.Err() == nil {
								log.Warn("ledger reconciliation failed", "error", err)
							}
						}
					}
				}
			}()
			log.Info("ledger reconciliation enabled", "interval", cfg.Ledger.ReconcileInterval, "threshold", cfg.Ledger.ReconcileThreshold)
		}
	}
	if budgetCfg != nil && budgetCfg.Enabled {
		log.Info("budget enabled", "tokens", budgetCfg.MonthlyTokens, "usd", budgetCfg.MonthlyUSD, "pricing_rules", len(budgetCfg.Pricing.Catalog), "require_shared_store", budgetCfg.RequireSharedStore)
	}
	warnBudgetReplicas(cfg, log)
	overrideStore := ratelimit.NewOverrideStore(cfg.RateLimit)

	// Cache (Fase 7). The cache.Config snapshot lets a reload keep the warm
	// cache when nothing relevant changed instead of wiping it on every SIGHUP.
	redisActive := redisStore.Active()
	cacheCfg := cacheConfigOf(cfg, redisActive)
	cacheInst := buildCacheForConfig(cacheCfg, redisStore, registry, log)

	// Build resilience configs from YAML
	retryCfg := resilience.RetryConfig{
		MaxAttempts: cfg.Resilience.Retry.MaxAttempts,
		BaseDelay:   cfg.Resilience.Retry.BaseDelay,
		MaxDelay:    cfg.Resilience.Retry.MaxDelay,
		Jitter:      true,
	}
	circuitCfg := resilience.CircuitConfig{
		FailureThreshold: cfg.Resilience.Circuit.FailureThreshold,
		OpenTimeout:      cfg.Resilience.Circuit.OpenTimeout,
		HalfOpenMax:      1,
	}
	hedgeCfg := struct {
		Enabled bool
		Delay   time.Duration
		Timeout time.Duration
	}{Enabled: cfg.Resilience.Hedge.Enabled, Delay: cfg.Resilience.Hedge.Delay, Timeout: cfg.Resilience.Hedge.Timeout}

	health := proxy.NewHealthHandler()
	healthOptions := buildHealthOptions(cfg)
	readiness := proxy.NewReadinessHandlerWithOptions(registry, health, healthOptions)
	healthProviders := proxy.NewHealthProvidersHandlerWithOptions(registry, healthOptions)
	mux := http.NewServeMux()
	rateLimitEnabled := &atomic.Bool{}
	rateLimitEnabled.Store(cfg.RateLimit.Enabled)
	authEnabled := &atomic.Bool{}
	authEnabled.Store(cfg.Auth.Enabled)
	cors := newDynamicCORS(cfg.CORS.AllowedOrigins)
	handlerOpts := proxy.NewHandlerWithCache(registry, cfg.FallbackChain, log, retryCfg, circuitCfg, hedgeCfg, limiter, overrideStore, budgetMgr, cfg.RateLimit.Enabled && cfg.RateLimit.TokenAware, cacheInst, cfg.Cache.TTL)
	embedHandler := proxy.NewEmbeddingsHandlerWithCache(registry, cfg.FallbackChain, log, limiter, overrideStore, cfg.RateLimit.Enabled && cfg.RateLimit.TokenAware, retryCfg, circuitCfg, budgetMgr, cacheInst, cfg.Cache.TTL)
	handlerOpts.SetTokenLimits(cfg.RateLimit.TokensPerMinute, cfg.RateLimit.TokenBurst)
	embedHandler.SetTokenLimits(cfg.RateLimit.TokensPerMinute, cfg.RateLimit.TokenBurst)
	handlerOpts.SetLedger(ledgerWriter)
	embedHandler.SetLedger(ledgerWriter)
	handlerOpts.SetCacheMaxTTL(cfg.Cache.MaxTTL)
	embedHandler.SetCacheMaxTTL(cfg.Cache.MaxTTL)
	mux.Handle("POST /v1/chat/completions", handlerOpts)
	mux.Handle("POST /v1/embeddings", embedHandler)
	mux.Handle("GET /v1/models", proxy.NewModelsHandler(registry))
	mux.Handle("GET /health", health)
	mux.Handle("GET /health/providers", healthProviders)
	mux.Handle("GET /livez", proxy.NewLivenessHandler(health))
	mux.Handle("GET /readyz", readiness)
	mux.Handle("GET /metrics", proxy.RequireMetricsToken(cfg.Server.MetricsToken, proxy.NewMetricsHandler()))

	var handler http.Handler = mux
	// Idempotency sits inside auth/rate-limit so keys are tenant-scoped and a
	// replay still consumes the request bucket but never a provider call.
	idemManager := idempotency.New(idempotencyConfig(cfg), redisStore)
	handler = idempotency.Middleware(idemManager, handler)
	// Keep this wrapper installed so admin/SIGHUP hot-reload can toggle the
	// feature without rebuilding the HTTP server.
	handler = proxy.RateLimitWithEnabled(limiter, overrideStore, rateLimitEnabled, handler)
	// Auth and CORS wrappers are always installed and read their flags/policy
	// atomically. Enabling them via SIGHUP/admin now takes effect immediately.
	trustedProxies := &config.TrustedProxySet{}
	if err := trustedProxies.Set(cfg.Server.TrustedProxies); err != nil {
		log.Error("invalid server.trusted_proxies", "error", err)
		os.Exit(1)
	}
	handler = auth.MiddlewareWithOptions(authStore, handler, auth.Options{
		Enabled:        authEnabled,
		TrustedProxies: trustedProxies,
	})
	handler = cors.Wrap(handler)
	if cfg.Auth.Enabled {
		log.Info("auth enabled", "keys", len(cfg.Auth.Keys), "pepper", cfg.Auth.KeyPepper != "")
	}
	if cfg.Server.MetricsToken != "" {
		log.Info("metrics scrape authentication enabled")
	}
	handler = proxy.Metrics(handler)
	handler = proxy.Tracing("llm-api-gateway")(handler)
	handler = proxy.SecurityHeaders(handler)
	handler = proxy.Logging(log, handler)
	handler = proxy.RequestID(handler)

	srv := &http.Server{
		Addr:              fmt.Sprintf(":%d", cfg.Server.Port),
		Handler:           handler,
		ReadTimeout:       cfg.Server.ReadTimeout,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      cfg.Server.WriteTimeout,
		IdleTimeout:       120 * time.Second,
	}
	// BaseContext lets shutdown cancel long-lived handlers (SSE) once the
	// drain grace period expires, so they do not hold the process open.
	baseCtx, cancelBase := context.WithCancel(context.Background())
	defer cancelBase()
	srv.BaseContext = func(net.Listener) context.Context { return baseCtx }

	// --- Fase 9: Control Plane & hot-reload ---
	var (
		currentCfg = cfg
		cfgMu      sync.RWMutex
		applyMu    sync.Mutex
		adminSrv   *admin.Server
		adminHTTP  *http.Server
	)
	// Tenants with active auth keys. The budget reconciler walks this list so
	// expired reservations are reclaimed even for tenants with no traffic.
	budgetTenants := &atomic.Value{}
	budgetTenants.Store(tenantsOf(cfg))

	// applyConfig is the central hot-reload entry: validates, rebuilds, and swaps live state.
	// It is used by admin API, SIGHUP, and file watcher. It holds applyMu to serialize.
	applyConfig := func(newCfg *config.Config) error {
		applyMu.Lock()
		defer applyMu.Unlock()

		if err := newCfg.Validate(); err != nil {
			return fmt.Errorf("validation failed: %w", err)
		}
		if strictMode {
			if err := newCfg.ValidateStrict(); err != nil {
				return fmt.Errorf("strict validation failed: %w", err)
			}
		}
		cfgMu.RLock()
		oldCfg := currentCfg
		cfgMu.RUnlock()
		// A snapshot loaded before the live one finished loading (slow SIGHUP
		// racing the watcher) must not roll the process back. The watcher
		// reports "already applied" instead of retrying.
		if newCfg.IsOlderThan(oldCfg) {
			log.Warn("skipping stale config snapshot; a newer config is already applied")
			return config.ErrStaleConfig
		}
		// Restart-only fields cannot be applied, but they must not block the
		// rest of the file: keep the running values and warn per field.
		for _, warning := range newCfg.ApplyReloadable(oldCfg) {
			log.Warn("config change requires restart; applied the remaining fields", "warning", warning)
		}
		if err := newCfg.ValidateReload(oldCfg); err != nil {
			return err
		}
		// rebuild providers
		newProviders, err := buildProviders(newCfg, log)
		if err != nil {
			return fmt.Errorf("provider build failed: %w", err)
		}
		newProviders = discoverModels(newCfg, newProviders, log)
		newWeighted := buildWeighted(newCfg, newProviders, log)
		newPricingCatalog, err := buildPricingCatalog(newCfg)
		if err != nil {
			return fmt.Errorf("pricing setup failed: %w", err)
		}

		// Redis: only touch the connection when the desired URL was not the
		// one that actually connected (or when an earlier attempt left it
		// inactive). A transient Redis outage must not block key rotation or
		// any other reload step; keep the previous backend and retry on the
		// next reload/restart.
		if newCfg.RateLimit.RedisURL != appliedRedisURL || (newCfg.RateLimit.RedisURL != "" && !redisStore.Active()) {
			if err := redisStore.ReplaceURL(newCfg.RateLimit.RedisURL); err != nil {
				log.Warn("redis backend update failed; keeping previous backend and retrying on the next reload", "error", err)
			} else {
				appliedRedisURL = newCfg.RateLimit.RedisURL
			}
		}

		// atomically update registry in place
		registry.ReloadWithCapabilities(newProviders, newCfg.ModelAliases, newWeighted, buildCapabilityTables(newCfg))

		// update idempotency policy; entries are dropped if limits change
		idemManager.UpdateConfig(idempotencyConfig(newCfg))

		// update limiter and overrides
		limiter.UpdateLimits(newCfg.RateLimit.RequestsPerMinute, newCfg.RateLimit.Burst)
		overrideStore.Reload(newCfg.RateLimit)
		rateLimitEnabled.Store(newCfg.RateLimit.Enabled)
		newBudgetCfg := newCfg.RateLimit.Budget
		if newBudgetCfg == nil {
			budgetMgr.UpdateConfig(false, 0, 0, 0, newPricingCatalog)
			budgetMgr.SetRequireSharedStore(false)
			budgetMgr.SetReservationTTL(0)
		} else {
			budgetMgr.UpdateConfig(newBudgetCfg.Enabled, newBudgetCfg.MonthlyTokens, newBudgetCfg.MonthlyUSD, newBudgetCfg.CostPerTokenUSD, newPricingCatalog)
			budgetMgr.SetRequireSharedStore(newBudgetCfg.RequireSharedStore)
			budgetMgr.SetReservationTTL(newBudgetCfg.ReservationTTL)
		}
		budgetTenants.Store(tenantsOf(newCfg))
		warnBudgetReplicas(newCfg, log)

		// auth: swap keys+pepper and the enabled flag. The middleware is
		// already installed, so enabling auth now takes effect immediately.
		authStore.ReloadWithPepper(newCfg.Auth.Keys, newCfg.Auth.KeyPepper)
		authWasEnabled := authEnabled.Swap(newCfg.Auth.Enabled)
		if authWasEnabled != newCfg.Auth.Enabled {
			log.Info("auth state changed", "enabled", newCfg.Auth.Enabled, "keys", len(newCfg.Auth.Keys))
		}

		// CORS policy
		cors.Set(newCfg.CORS.AllowedOrigins)
		if err := trustedProxies.Set(newCfg.Server.TrustedProxies); err != nil {
			return fmt.Errorf("server.trusted_proxies: %w", err)
		}

		// Logging: level is reloadable, format is not. Rejecting the format
		// change with a warning keeps the current handler and the reload.
		if err := logCtl.SetLevel(newCfg.Logging.Level); err != nil {
			return fmt.Errorf("logging.level: %w", err)
		}
		if err := logCtl.SetFormat(newCfg.Logging.Format); err != nil {
			log.Warn("logging.format change ignored; restart required", "error", err, "current", oldCfg.Logging.Format, "requested", newCfg.Logging.Format)
			// Do not store a format the handler did not adopt: GET/PATCH and
			// the next reload must keep seeing the effective value.
			newCfg.Logging.Format = oldCfg.Logging.Format
		}

		healthOptions = buildHealthOptions(newCfg)
		readiness.SetOptions(healthOptions)
		healthProviders.SetOptions(healthOptions)

		// cache: rebuild only when a relevant setting changed. A TTL or limit
		// that did not change keeps the warm cache (and its Redis contents).
		newRedisActive := redisStore.Active()
		newCacheCfg := cacheConfigOf(newCfg, newRedisActive)
		newCache := cache.BuildIfChanged(cacheInst, cacheCfg, newCacheCfg, func(cc cache.Config) cache.Cache {
			return buildCacheForConfig(cc, redisStore, registry, log)
		})
		handlerOpts.SetCache(newCache, newCfg.Cache.TTL)
		embedHandler.SetCache(newCache, newCfg.Cache.TTL)
		handlerOpts.SetCacheMaxTTL(newCfg.Cache.MaxTTL)
		embedHandler.SetCacheMaxTTL(newCfg.Cache.MaxTTL)
		cacheInst = newCache
		cacheCfg = newCacheCfg

		// resilience
		newRetryCfg := resilience.RetryConfig{
			MaxAttempts: newCfg.Resilience.Retry.MaxAttempts,
			BaseDelay:   newCfg.Resilience.Retry.BaseDelay,
			MaxDelay:    newCfg.Resilience.Retry.MaxDelay,
			Jitter:      true,
		}
		newCircuitCfg := resilience.CircuitConfig{
			FailureThreshold: newCfg.Resilience.Circuit.FailureThreshold,
			OpenTimeout:      newCfg.Resilience.Circuit.OpenTimeout,
			HalfOpenMax:      1,
		}
		newHedgeCfg := struct {
			Enabled bool
			Delay   time.Duration
			Timeout time.Duration
		}{Enabled: newCfg.Resilience.Hedge.Enabled, Delay: newCfg.Resilience.Hedge.Delay, Timeout: newCfg.Resilience.Hedge.Timeout}
		handlerOpts.SetRetryConfig(newRetryCfg)
		handlerOpts.SetCircuitConfig(newCircuitCfg)
		handlerOpts.SetHedgeConfig(newHedgeCfg)
		handlerOpts.SetTokenAware(newCfg.RateLimit.Enabled && newCfg.RateLimit.TokenAware)
		embedHandler.SetTokenAware(newCfg.RateLimit.Enabled && newCfg.RateLimit.TokenAware)
		handlerOpts.SetTokenLimits(newCfg.RateLimit.TokensPerMinute, newCfg.RateLimit.TokenBurst)
		embedHandler.SetTokenLimits(newCfg.RateLimit.TokensPerMinute, newCfg.RateLimit.TokenBurst)
		embedHandler.SetResilience(newRetryCfg, newCircuitCfg)
		handlerOpts.SetFallbackChain(newCfg.FallbackChain)
		embedHandler.SetFallbackChain(newCfg.FallbackChain)

		// update currentCfg
		cfgMu.Lock()
		currentCfg = newCfg
		cfgMu.Unlock()

		// sync admin server: the key rotates live; bind/port/pprof were
		// rejected by ValidateReload above.
		if adminSrv != nil {
			adminSrv.SetAPIKey(adminAPIKey(newCfg))
			adminSrv.SetRequireAuth(!newCfg.Admin.AllowInsecure)
			adminSrv.SetTrustedProxies(newCfg.Server.TrustedProxies)
			adminSrv.SetConfig(newCfg.Clone())
		}

		log.Info("config reloaded", "providers", len(newProviders), "fallback", newCfg.FallbackChain, "auth", newCfg.Auth.Enabled)
		return nil
	}

	// Budget reservation hygiene: reclaim leases that were never committed.
	// One minute is frequent enough to keep quota accurate without hammering
	// Redis (the operation is a no-op for tenants without stale leases).
	reconcileCtx, reconcileCancel := context.WithCancel(context.Background())
	defer reconcileCancel()
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-reconcileCtx.Done():
				return
			case <-ticker.C:
				tenants, _ := budgetTenants.Load().([]string)
				for _, tenant := range tenants {
					if _, err := budgetMgr.Reconcile(tenant); err != nil {
						log.Warn("budget reconcile failed", "tenant", tenant, "error", err)
					}
				}
			}
		}
	}()

	// admin server (Fase 9) on the configured admin bind address (loopback by default)
	if cfg.Admin.AllowInsecure {
		log.Warn("admin API running without authentication (admin.allow_insecure=true); bind is restricted to localhost", "addr", cfg.Admin.BindAddress)
	}
	adminSrv = admin.New(log, adminAPIKey(cfg), *configPath, currentCfg, registry, applyConfig, nil)
	if controlPlane != nil {
		adminSrv.SetControlPlane(controlPlane)
	}
	adminSrv.SetPprofEnabled(cfg.Admin.PprofEnabled)
	adminSrv.SetRequireAuth(!cfg.Admin.AllowInsecure)
	adminHTTP = &http.Server{
		Addr:              fmt.Sprintf("%s:%d", cfg.Admin.BindAddress, cfg.Admin.Port),
		Handler:           adminSrv.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	go func() {
		log.Info("admin listening", "addr", adminHTTP.Addr, "pprof", cfg.Admin.PprofEnabled)
		if err := adminHTTP.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("admin server error", "error", err)
		}
	}()

	// file watcher (polling). Errors are retried with backoff by config.Watch;
	// WatchWithErrorHandler surfaces them for logging.
	watchCtx, watchCancel := context.WithCancel(context.Background())
	defer watchCancel()
	go func() {
		if err := config.WatchWithErrorHandler(watchCtx, *configPath, time.Second, func(newCfg *config.Config) error {
			log.Info("file watcher detected change, reloading")
			if err := applyConfig(newCfg); err != nil {
				if errors.Is(err, config.ErrStaleConfig) {
					log.Info("watch reload skipped: a newer config is already applied")
					return err
				}
				log.Error("watch reload failed, keeping old config", "error", err)
				return err
			}
			return nil
		}, func(err error) {
			log.Warn("config watcher retrying", "error", err)
		}); err != nil && !errors.Is(err, context.Canceled) {
			log.Error("watch error", "error", err)
		}
	}()

	// SIGHUP handler
	hupCh := make(chan os.Signal, 1)
	signal.Notify(hupCh, syscall.SIGHUP)
	go func() {
		for range hupCh {
			log.Info("SIGHUP received, reloading config")
			newCfg, err := config.Load(*configPath)
			if err != nil {
				log.Error("SIGHUP reload failed", "error", err)
				continue
			}
			if err := applyConfig(newCfg); err != nil {
				if errors.Is(err, config.ErrStaleConfig) {
					log.Info("SIGHUP reload skipped: a newer config is already applied")
					continue
				}
				log.Error("SIGHUP apply failed", "error", err)
				continue
			}
			log.Info("SIGHUP reload succeeded")
		}
	}()

	serverErr := make(chan error, 1)
	go func() {
		log.Info("gateway listening", "addr", srv.Addr)
		serverErr <- srv.ListenAndServe()
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

	select {
	case err := <-serverErr:
		if !errors.Is(err, http.ErrServerClosed) {
			log.Error("server error", "error", err)
			os.Exit(1)
		}
	case <-quit:
		log.Info("shutting down, draining")
		// Fase 10: mark as not ready so /readyz fails and K8s stops routing before drain
		health.SetReady(false)
		// Give kube-proxy / load balancer time to remove the endpoint (5s).
		// This is a pre-drain wait, not a second drain sleep.
		time.Sleep(5 * time.Second)
		// shutdown admin and pprof first
		ctxA, cancelA := context.WithTimeout(context.Background(), 5*time.Second)
		_ = adminHTTP.Shutdown(ctxA)
		cancelA()
		watchCancel()
		reconcileCancel()
		signal.Stop(hupCh)

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- srv.Shutdown(ctx) }()
		select {
		case err := <-done:
			cancelBase()
			if err != nil {
				log.Error("graceful shutdown failed", "error", err)
			}
		case <-time.After(5 * time.Second):
			// SSE and long-poll handlers only observe cancellation through the
			// request context. Cancel BaseContext after the drain grace so they
			// can emit a terminal error and return instead of holding shutdown.
			log.Warn("drain grace elapsed; cancelling in-flight requests")
			cancelBase()
			if err := <-done; err != nil && !errors.Is(err, context.DeadlineExceeded) {
				log.Error("graceful shutdown failed", "error", err)
			}
		}
	}
}

func buildWeighted(cfg *config.Config, providers []provider.Provider, log *slog.Logger) map[string][]proxy.WeightedConfig {
	// helper to filter weighted entries to only known providers
	known := make(map[string]bool, len(providers))
	for _, p := range providers {
		known[p.Name()] = true
	}
	weighted := make(map[string][]proxy.WeightedConfig)
	for model, entries := range cfg.Routing.Weighted {
		var we []proxy.WeightedConfig
		for _, e := range entries {
			name := e.ProviderName()
			if !known[name] {
				log.Warn("routing.weighted entry references a provider that was not built", "model", model, "provider", name)
				continue
			}
			we = append(we, proxy.WeightedConfig{
				Provider: name,
				Weight:   e.Weight,
			})
		}
		if len(we) > 0 {
			weighted[model] = we
		}
	}
	return weighted
}

func buildPricingCatalog(cfg *config.Config) (*pricing.Catalog, error) {
	if cfg.RateLimit.Budget == nil {
		// cost_per_token_usd is expressed per token (0.00001 = 10 USD per 1M).
		return pricing.NewCatalogWithFallbackPerToken(nil, 0.00001, pricing.DefaultCurrency, "", pricing.UnknownUseFallback)
	}
	p := cfg.RateLimit.Budget.Pricing
	rules := make([]pricing.Rule, 0, len(p.Catalog))
	for _, rule := range p.Catalog {
		rules = append(rules, pricing.Rule{
			Provider:                      rule.Provider,
			Model:                         rule.Model,
			InputPerMillionTokensUSD:      rule.InputPerMillionTokensUSD,
			OutputPerMillionTokensUSD:     rule.OutputPerMillionTokensUSD,
			EmbeddingPerMillionTokensUSD:  rule.EmbeddingPerMillionTokensUSD,
			CacheReadPerMillionTokensUSD:  rule.CacheReadPerMillionTokensUSD,
			CacheWritePerMillionTokensUSD: rule.CacheWritePerMillionTokensUSD,
		})
	}
	// The fallback is stored as USD per token; the per-million constructor
	// avoids under-pricing unknown models by a factor of 1,000,000.
	return pricing.NewCatalogWithFallbackPerToken(rules, cfg.RateLimit.Budget.CostPerTokenUSD, p.Currency, p.Version, p.UnknownModelPolicy)
}

func buildHealthOptions(cfg *config.Config) proxy.HealthOptions {
	return proxy.HealthOptions{
		ReadinessCacheTTL:   cfg.Health.ReadinessCacheTTL,
		CheckTimeout:        cfg.Health.CheckTimeout,
		ProviderTimeout:     cfg.Health.ProviderTimeout,
		SkipExpensiveChecks: cfg.Health.SkipExpensiveChecks,
	}
}

func adminAPIKey(cfg *config.Config) string {
	if cfg.Admin.APIKey != "" {
		return cfg.Admin.APIKey
	}
	return os.Getenv("ADMIN_API_KEY")
}

// tenantsOf returns the distinct non-empty tenants with configured auth keys.
func tenantsOf(cfg *config.Config) []string {
	seen := make(map[string]bool, len(cfg.Auth.Keys))
	var out []string
	for _, k := range cfg.Auth.Keys {
		if k.Tenant == "" || seen[k.Tenant] {
			continue
		}
		seen[k.Tenant] = true
		out = append(out, k.Tenant)
	}
	return out
}

// replicaCount reads GATEWAY_REPLICAS (set by the deployment manifest). It is
// best effort: a missing value assumes a single replica.
func replicaCount() int {
	n, err := strconv.Atoi(os.Getenv("GATEWAY_REPLICAS"))
	if err != nil || n < 1 {
		return 1
	}
	return n
}

// warnBudgetReplicas makes the dangerous multi-replica budget mode visible.
// Per-process accounting multiplies a monthly quota by the replica count, so
// operators must either enable require_shared_store or accept the risk.
func warnBudgetReplicas(cfg *config.Config, log *slog.Logger) {
	b := cfg.RateLimit.Budget
	if b == nil || !b.Enabled || b.RequireSharedStore {
		return
	}
	if replicas := replicaCount(); replicas > 1 {
		log.Warn("budget enabled without require_shared_store in a multi-replica deployment; each replica enforces its own quota",
			"replicas", replicas)
	}
}

func semanticEmbedder(registry *proxy.Registry, model string) cache.EmbeddingFunc {
	if registry == nil || model == "" {
		return nil
	}
	return func(ctx context.Context, text string) ([]float32, error) {
		p, err := registry.Resolve(model)
		if err != nil {
			return nil, err
		}
		embedder, ok := p.(provider.Embedder)
		if !ok {
			return nil, fmt.Errorf("provider %s does not support embeddings", p.Name())
		}
		resp, err := embedder.Embed(ctx, provider.EmbeddingRequest{Model: model, Input: text})
		if err != nil {
			return nil, err
		}
		if len(resp.Data) == 0 || len(resp.Data[0].Embedding) == 0 {
			return nil, fmt.Errorf("provider returned an empty embedding")
		}
		return resp.Data[0].Embedding, nil
	}
}

// buildCapabilityTables converts providers[].capabilities into per-provider
// tables. A table with only a kind still enables provider-kind defaults.
func buildCapabilityTables(cfg *config.Config) map[string]capability.Table {
	if len(cfg.Providers) == 0 {
		return nil
	}
	tables := make(map[string]capability.Table, len(cfg.Providers))
	for name, pc := range cfg.Providers {
		tables[name] = capability.NewTable(pc.ResolvedType(), pc.Preset, pc.Capabilities)
	}
	return tables
}

func idempotencyConfig(cfg *config.Config) idempotency.Config {
	c := cfg.Idempotency
	return idempotency.Config{
		Enabled:       c.Enabled,
		TTL:           c.TTL,
		MaxEntries:    c.MaxEntries,
		MaxBytes:      c.MaxBytes,
		EntryMaxBytes: c.EntryMaxBytes,
		WaitTimeout:   c.WaitTimeout,
		LockTTL:       c.LockTTL,
	}
}

// acceptedProviderTypes mirrors the config validator's type allowlist so a
// hand-built config (admin patch, tests) gets the same actionable startup
// error as a YAML typo.
var acceptedProviderTypes = []string{"anthropic", "gemini", "openai", "openai-compatible"}

// providerDisabledReason explains why Enabled() rejected a configured
// provider. A keyless backend must set auth.type: none explicitly.
func providerDisabledReason(pc config.ProviderConfig) string {
	if pc.APIKey == "" {
		return "api_key is empty"
	}
	return "api_key is an unresolved environment placeholder"
}

// discoveryEnabled reports the effective discover flag. nil keeps the config
// default (discover when the model list is empty and a models path exists);
// only an explicit false disables it.
func discoveryEnabled(pc config.ProviderConfig) bool {
	return pc.Discover == nil || *pc.Discover
}

// nativeIgnoredFields lists wiring a native adapter cannot honor. setDefaults
// fills generic defaults, so only values that differ from those defaults are
// reported; a base config must not produce a warning.
func nativeIgnoredFields(pc config.ProviderConfig) []string {
	var fields []string
	if !isNativeDefaultAuth(pc) {
		fields = append(fields, "auth")
	}
	if len(pc.Headers) > 0 {
		fields = append(fields, "headers")
	}
	if len(pc.Query) > 0 {
		fields = append(fields, "query")
	}
	if !isDefaultProviderPaths(pc.Paths) {
		fields = append(fields, "paths")
	}
	return fields
}

func isNativeDefaultAuth(pc config.ProviderConfig) bool {
	auth := pc.Auth
	// The generic bearer default is what setDefaults writes when the operator
	// only sets type: anthropic/gemini; do not warn about it.
	if auth.Type == "bearer" && strings.EqualFold(auth.Header, "Authorization") &&
		(auth.Scheme == "" || strings.EqualFold(auth.Scheme, "Bearer")) {
		return true
	}
	wantHeader := "x-api-key"
	if pc.ResolvedType() == "gemini" {
		wantHeader = "x-goog-api-key"
	}
	return auth.Type == "header" && strings.EqualFold(auth.Header, wantHeader) && auth.Scheme == ""
}

func isDefaultProviderPaths(paths config.ProviderPathsConfig) bool {
	if paths == (config.ProviderPathsConfig{}) {
		return true
	}
	return paths.Chat == "/chat/completions" &&
		paths.Embeddings == "/embeddings" &&
		paths.Models == "/models" &&
		(paths.Health == "/models" || paths.Health == "")
}

// buildProviders constructs a Provider for every enabled provider in
// deterministic name order. The config key becomes the provider name for
// openai-compatible endpoints; native adapters keep their built-in name.
func buildProviders(cfg *config.Config, log *slog.Logger) ([]provider.Provider, error) {
	names := make([]string, 0, len(cfg.Providers))
	for name := range cfg.Providers {
		names = append(names, name)
	}
	sort.Strings(names)

	providers := make([]provider.Provider, 0, len(names))
	for _, name := range names {
		pc := cfg.Providers[name]
		if !pc.Enabled() {
			log.Debug("provider disabled", "name", name, "type", pc.ResolvedType(), "reason", providerDisabledReason(pc))
			continue
		}

		var p provider.Provider
		switch pc.ResolvedType() {
		case "openai", "openai-compatible":
			// The native openai kind is wire-compatible: both use the
			// configurable adapter so vendor paths/auth/headers apply. The
			// config layer has already filled the historical /chat/completions,
			// /embeddings, /models and /models health defaults.
			p = provider.NewOpenAICompatible(provider.OpenAICompatibleOptions{
				Name:              name,
				APIKey:            pc.APIKey,
				BaseURL:           pc.BaseURL,
				Timeout:           pc.Timeout,
				Models:            pc.Models,
				AuthType:          pc.Auth.Type,
				AuthHeader:        pc.Auth.Header,
				AuthScheme:        pc.Auth.Scheme,
				Headers:           pc.Headers,
				Query:             pc.Query,
				ChatPath:          pc.Paths.Chat,
				EmbeddingsPath:    pc.Paths.Embeddings,
				ModelsPath:        pc.Paths.Models,
				HealthPath:        pc.Paths.Health,
				Discover:          discoveryEnabled(pc),
				AllowPrivate:      pc.AllowPrivate,
				StreamIdleTimeout: pc.StreamIdleTimeout,
			})
		case "anthropic":
			if fields := nativeIgnoredFields(pc); len(fields) > 0 {
				log.Warn("native adapter ignores configured endpoint wiring",
					"provider", name, "type", pc.ResolvedType(), "fields", strings.Join(fields, ", "))
			}
			p = provider.NewAnthropicWithOptions(pc.APIKey, pc.BaseURL, pc.Timeout, pc.Models, provider.HTTPOptions{
				AllowPrivate:      pc.AllowPrivate,
				StreamIdleTimeout: pc.StreamIdleTimeout,
			})
		case "gemini":
			if fields := nativeIgnoredFields(pc); len(fields) > 0 {
				log.Warn("native adapter ignores configured endpoint wiring",
					"provider", name, "type", pc.ResolvedType(), "fields", strings.Join(fields, ", "))
			}
			p = provider.NewGeminiWithOptions(pc.APIKey, pc.BaseURL, pc.Timeout, pc.Models, provider.HTTPOptions{
				AllowPrivate:      pc.AllowPrivate,
				StreamIdleTimeout: pc.StreamIdleTimeout,
			})
		default:
			return nil, fmt.Errorf("provider %q has unsupported type %q; accepted type values: %s",
				name, pc.ResolvedType(), strings.Join(acceptedProviderTypes, ", "))
		}
		providers = append(providers, p)
		log.Info("provider configured", "name", name, "type", pc.ResolvedType(), "models", pc.Models)
	}

	if len(providers) == 0 {
		configured := "none"
		if len(names) > 0 {
			parts := make([]string, 0, len(names))
			for _, name := range names {
				pc := cfg.Providers[name]
				parts = append(parts, fmt.Sprintf("%s (%s; %s)", name, pc.ResolvedType(), providerDisabledReason(pc)))
			}
			configured = strings.Join(parts, ", ")
		}
		return nil, fmt.Errorf("no providers enabled: configured: %s; set a resolved api_key or auth.type: none; accepted type values: %s",
			configured, strings.Join(acceptedProviderTypes, ", "))
	}

	built := make(map[string]bool, len(providers))
	for _, p := range providers {
		built[p.Name()] = true
	}
	for _, name := range cfg.FallbackChain {
		if !built[name] {
			log.Warn("fallback_chain references a provider that was not built", "provider", name)
		}
	}
	return providers, nil
}

type modelDiscoverer interface {
	DiscoverModels(ctx context.Context) ([]string, error)
	SetModels(models []string)
}

// discoverModels attempts to auto-discover models for providers with empty model list (Fase 8).
func discoverModels(cfg *config.Config, providers []provider.Provider, log *slog.Logger) []provider.Provider {
	for i, p := range providers {
		if len(p.Models()) > 0 {
			continue
		}
		pc, configured := cfg.Providers[p.Name()]
		if configured && !discoveryEnabled(pc) {
			log.Debug("model discovery disabled by configuration", "provider", p.Name())
			continue
		}
		d, ok := p.(modelDiscoverer)
		if !ok {
			log.Debug("provider does not support model discovery", "provider", p.Name())
			continue
		}
		attrs := []any{"provider", p.Name()}
		if configured {
			attrs = append(attrs, "path", pc.Paths.Models)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		models, err := d.DiscoverModels(ctx)
		cancel()
		if err != nil {
			log.Warn("auto-discovery failed, provider has no models", append(attrs, "error", err)...)
			continue
		}
		if len(models) == 0 {
			log.Warn("auto-discovery returned no models", attrs...)
			continue
		}
		log.Info("auto-discovered models", append(attrs, "models", models)...)
		d.SetModels(models)
		providers[i] = p
	}
	return providers
}
