package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/Francisco-cor/LLM-API-Gateway/internal/budget"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/cache"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/capability"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/ledger"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/metrics"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/pricing"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/provider"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/ratelimit"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/resilience"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/tenant"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/translate"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
)

const (
	// maxBodySize accommodates vision/audio payloads. Requests above it are
	// rejected before any provider sees them.
	maxBodySize = 8 << 20 // 8 MiB

	defaultCacheTTL    = 5 * time.Minute
	defaultCacheMaxTTL = 24 * time.Hour

	// streamWriteTimeout is refreshed before every SSE chunk. A healthy stream
	// keeps extending it; a client that stops reading trips it instead of
	// holding a provider connection (and the goroutine) forever.
	streamWriteTimeout = 60 * time.Second

	// streamFirstChunkTimeout bounds how long a provider may take to send the
	// first SSE event after accepting the request. A provider that returns
	// headers and then stalls would otherwise pin the handler forever because
	// nothing is written and http.Server.WriteTimeout cannot fire.
	streamFirstChunkTimeout = 60 * time.Second

	// streamIdleTimeout bounds the gap between upstream SSE chunks. Slow
	// providers legitimately pause between tokens, but an unbounded pause is
	// indistinguishable from a dead connection.
	streamIdleTimeout = 120 * time.Second

	// defaultHedgeTimeout bounds hedged dispatch when resilience.hedge.timeout
	// is unset. It is deliberately a request-scale budget, not a retry-backoff
	// derivative.
	defaultHedgeTimeout = 60 * time.Second

	// singleFlightBudget bounds a coalesced provider call after the leader's
	// request context is detached. The call is shared by every waiter, so it
	// cannot inherit any single caller's cancellation; it still needs its own
	// deadline so an abandoned flight cannot run forever.
	singleFlightBudget = 2 * time.Minute
)

// Handler serves POST /v1/chat/completions, routing each request to the
// provider that owns the requested model and falling back through
// fallbackChain on retryable errors. It integrates retry, circuit breaker
// and hedge per Fase 4, and token-aware rate limit + budget per Fase 6,
// and response caching per Fase 7.
// It supports hot-reload via Update* methods protected by mu.
type Handler struct {
	registry *Registry
	log      *slog.Logger

	mu            sync.RWMutex
	fallbackChain []string
	retryCfg      resilience.RetryConfig
	circuitCfg    resilience.CircuitConfig
	circuits      map[string]*resilience.Breaker
	circuitsMu    sync.RWMutex
	hedgeCfg      hedgeConfig
	limiter       ratelimit.Backend
	overrideStore *ratelimit.OverrideStore
	budgetMgr     *budget.Manager
	tokenAware    bool
	tokenRPM      int
	tokenBurst    int
	cache         cache.Cache
	cacheTTL      time.Duration
	cacheMaxTTL   time.Duration
	ledger        *ledger.Writer

	streamFirstChunk time.Duration
	streamIdle       time.Duration

	// flight coalesces concurrent cache misses for the same key. It must live
	// for the handler's lifetime, not per request.
	flight cache.Group
}

type hedgeConfig struct {
	Enabled bool
	Delay   time.Duration
	// Timeout bounds the whole hedged race. Zero means defaultHedgeTimeout.
	Timeout time.Duration
}

// errHedgeUnavailable signals that hedging did not run (fewer than two healthy
// candidates). It is not a provider failure and must not replace lastErr.
var errHedgeUnavailable = errors.New("hedge unavailable: fewer than two healthy fallback candidates")

// NewHandler creates a chat completions Handler with default resilience.
func NewHandler(registry *Registry, fallbackChain []string, log *slog.Logger) *Handler {
	return NewHandlerWithResilience(registry, fallbackChain, log, resilience.DefaultRetryConfig(), resilience.DefaultCircuitConfig(), hedgeConfig{Enabled: false, Delay: 300 * time.Millisecond})
}

// NewHandlerWithResilience allows custom resilience config (from config.yaml).
func NewHandlerWithResilience(registry *Registry, fallbackChain []string, log *slog.Logger, retryCfg resilience.RetryConfig, circuitCfg resilience.CircuitConfig, hedge hedgeConfig) *Handler {
	return NewHandlerWithResilienceAndBudget(registry, fallbackChain, log, retryCfg, circuitCfg, hedge, nil, nil, nil, false)
}

// NewHandlerWithBudget creates a handler with default resilience and a budget
// manager. It keeps budget integration usable without exposing the internal
// hedge configuration type to external packages.
func NewHandlerWithBudget(registry *Registry, fallbackChain []string, log *slog.Logger, budgetMgr *budget.Manager) *Handler {
	return NewHandlerWithResilienceAndBudget(registry, fallbackChain, log, resilience.DefaultRetryConfig(), resilience.DefaultCircuitConfig(), hedgeConfig{}, nil, nil, budgetMgr, false)
}

// NewHandlerWithResilienceAndBudget extends NewHandlerWithResilience with Fase 6 budget and token-aware rate limit.
func NewHandlerWithResilienceAndBudget(registry *Registry, fallbackChain []string, log *slog.Logger, retryCfg resilience.RetryConfig, circuitCfg resilience.CircuitConfig, hedge hedgeConfig, limiter ratelimit.Backend, overrides *ratelimit.OverrideStore, budgetMgr *budget.Manager, tokenAware bool) *Handler {
	return NewHandlerWithCache(registry, fallbackChain, log, retryCfg, circuitCfg, hedge, limiter, overrides, budgetMgr, tokenAware, nil, 0)
}

// NewHandlerWithRateLimit creates a handler with a rate-limit backend and
// token-aware budgeting. It keeps the internal hedge type private while
// giving tests and embedders a way to exercise token limiting.
func NewHandlerWithRateLimit(registry *Registry, fallbackChain []string, log *slog.Logger, limiter ratelimit.Backend, overrides *ratelimit.OverrideStore, budgetMgr *budget.Manager, tokenAware bool) *Handler {
	return NewHandlerWithResilienceAndBudget(registry, fallbackChain, log, resilience.DefaultRetryConfig(), resilience.DefaultCircuitConfig(), hedgeConfig{}, limiter, overrides, budgetMgr, tokenAware)
}

// NewHandlerWithCache extends with Fase 7 cache support.
func NewHandlerWithCache(registry *Registry, fallbackChain []string, log *slog.Logger, retryCfg resilience.RetryConfig, circuitCfg resilience.CircuitConfig, hedge hedgeConfig, limiter ratelimit.Backend, overrides *ratelimit.OverrideStore, budgetMgr *budget.Manager, tokenAware bool, c cache.Cache, ttl time.Duration) *Handler {
	h := &Handler{
		registry:      registry,
		fallbackChain: fallbackChain,
		log:           log,
		retryCfg:      retryCfg,
		circuitCfg:    circuitCfg,
		circuits:      make(map[string]*resilience.Breaker),
		hedgeCfg:      hedge,
		limiter:       limiter,
		overrideStore: overrides,
		budgetMgr:     budgetMgr,
		tokenAware:    tokenAware,
		cache:         c,
		cacheTTL:      ttl,
		cacheMaxTTL:   defaultCacheMaxTTL,

		streamFirstChunk: streamFirstChunkTimeout,
		streamIdle:       streamIdleTimeout,
	}
	// pre-create breakers for known providers
	for _, p := range registry.All() {
		h.circuits[p.Name()] = resilience.NewBreaker(circuitCfg)
	}
	return h
}

// Hot-reload helpers (Fase 9) — all protected by mu.

// SetFallbackChain updates fallback chain atomically.
func (h *Handler) SetFallbackChain(chain []string) {
	h.mu.Lock()
	h.fallbackChain = append([]string(nil), chain...)
	h.mu.Unlock()
}

// SetTokenLimits updates the token-per-minute bucket used by token-aware
// limiting. Request RPM and token budgets are different units and must not
// share the request burst capacity.
func (h *Handler) SetTokenLimits(tokensPerMinute, tokenBurst int) {
	h.mu.Lock()
	h.tokenRPM = tokensPerMinute
	h.tokenBurst = tokenBurst
	h.mu.Unlock()
}

// SetRetryConfig updates retry config.
func (h *Handler) SetRetryConfig(cfg resilience.RetryConfig) {
	h.mu.Lock()
	h.retryCfg = cfg
	h.mu.Unlock()
}

// SetCircuitConfig updates circuit breaker thresholds for all breakers and future ones.
func (h *Handler) SetCircuitConfig(cfg resilience.CircuitConfig) {
	h.mu.Lock()
	h.circuitCfg = cfg
	h.mu.Unlock()
	h.circuitsMu.RLock()
	for _, b := range h.circuits {
		b.UpdateConfig(cfg)
	}
	h.circuitsMu.RUnlock()
}

// SetHedgeConfig updates hedge config.
func (h *Handler) SetHedgeConfig(cfg hedgeConfig) {
	h.mu.Lock()
	h.hedgeCfg = cfg
	h.mu.Unlock()
}

// SetHedge updates hedge behaviour without exposing the internal hedgeConfig
// type. main can call it during startup and hot reload; tests use it to
// exercise hedged dispatch from outside this package.
func (h *Handler) SetHedge(enabled bool, delay time.Duration) {
	if delay <= 0 {
		delay = 300 * time.Millisecond
	}
	h.SetHedgeConfig(hedgeConfig{Enabled: enabled, Delay: delay, Timeout: defaultHedgeTimeout})
}

// SetHedgeTimeout updates only the hedged-dispatch budget. A non-positive
// value restores the built-in 60s default.
func (h *Handler) SetHedgeTimeout(timeout time.Duration) {
	if timeout <= 0 {
		timeout = defaultHedgeTimeout
	}
	h.mu.Lock()
	h.hedgeCfg.Timeout = timeout
	h.mu.Unlock()
}

// SetTokenAware enables or disables the per-request token bucket during a
// configuration reload without rebuilding the HTTP handler chain.
func (h *Handler) SetTokenAware(enabled bool) {
	h.mu.Lock()
	h.tokenAware = enabled
	h.mu.Unlock()
}

func (h *Handler) tokenAwareEnabled() bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.tokenAware
}

// SetCache updates cache instance and TTL atomically.
func (h *Handler) SetCache(c cache.Cache, ttl time.Duration) {
	h.mu.Lock()
	h.cache = c
	h.cacheTTL = ttl
	h.mu.Unlock()
}

// SetCacheTTL updates only TTL.
func (h *Handler) SetCacheTTL(ttl time.Duration) {
	h.mu.Lock()
	h.cacheTTL = ttl
	h.mu.Unlock()
}

// SetCacheMaxTTL bounds any caller-supplied X-Cache-TTL. main should wire this
// to cache.max_ttl during startup and hot reload. A non-positive value disables
// the cap.
func (h *Handler) SetCacheMaxTTL(max time.Duration) {
	h.mu.Lock()
	h.cacheMaxTTL = max
	h.mu.Unlock()
}

// SetLedger installs the append-only usage ledger. A nil writer disables it.
func (h *Handler) SetLedger(writer *ledger.Writer) {
	h.mu.Lock()
	h.ledger = writer
	h.mu.Unlock()
}

func (h *Handler) ledgerWriter() *ledger.Writer {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.ledger
}

// getFallbackChain returns a copy under RLock.
func (h *Handler) tokenLimits() (int, int) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.tokenRPM, h.tokenBurst
}

func (h *Handler) getFallbackChain() []string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return append([]string(nil), h.fallbackChain...)
}

func (h *Handler) getRetryConfig() resilience.RetryConfig {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.retryCfg
}

func (h *Handler) getHedgeConfig() hedgeConfig {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.hedgeCfg
}

// SetStreamTimeouts overrides the SSE stall bounds. The first value bounds the
// wait for the first upstream chunk; the second bounds the gap between chunks.
// Non-positive values restore the documented defaults.
func (h *Handler) SetStreamTimeouts(firstChunk, idle time.Duration) {
	if firstChunk <= 0 {
		firstChunk = streamFirstChunkTimeout
	}
	if idle <= 0 {
		idle = streamIdleTimeout
	}
	h.mu.Lock()
	h.streamFirstChunk = firstChunk
	h.streamIdle = idle
	h.mu.Unlock()
}

func (h *Handler) getStreamTimeouts() (time.Duration, time.Duration) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	first, idle := h.streamFirstChunk, h.streamIdle
	if first <= 0 {
		first = streamFirstChunkTimeout
	}
	if idle <= 0 {
		idle = streamIdleTimeout
	}
	return first, idle
}

func (h *Handler) getCache() (cache.Cache, time.Duration, time.Duration) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	// cacheMaxTTL is initialized to defaultCacheMaxTTL by the constructor. A
	// non-positive value here is the documented "no cap" contract, so it must
	// not be silently replaced by the default again.
	return h.cache, h.cacheTTL, h.cacheMaxTTL
}

func (h *Handler) getCircuitConfig() resilience.CircuitConfig {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.circuitCfg
}

func (h *Handler) breakerFor(name string) *resilience.Breaker {
	h.circuitsMu.RLock()
	b, ok := h.circuits[name]
	h.circuitsMu.RUnlock()
	if ok {
		return b
	}
	h.circuitsMu.Lock()
	defer h.circuitsMu.Unlock()
	if b, ok := h.circuits[name]; ok {
		return b
	}
	cfg := h.getCircuitConfig()
	if cfg.FailureThreshold == 0 {
		cfg = resilience.DefaultCircuitConfig()
	}
	b = resilience.NewBreaker(cfg)
	h.circuits[name] = b
	return b
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	startedAt := time.Now()
	r.Body = http.MaxBytesReader(w, r.Body, maxBodySize)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request body too large (max 8MiB)")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid_request_error", "cannot read request body")
		return
	}

	req, err := decodeChatRequest(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid JSON body: "+err.Error())
		return
	}
	if req.Model == "" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", `"model" field is required`)
		return
	}
	if len(req.Messages) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_request_error", `"messages" must be a non-empty array`)
		return
	}

	// Capability check runs before rate-limit/budget accounting and before any
	// provider call. dispatch/openStream repeat it because weighted routing may
	// resolve a different (still capable) provider; the early check exists so a
	// client error never consumes token quota.
	if _, err := h.registry.ResolveForChat(req.Model, capability.ChatRequirements(req)); err != nil {
		writeDispatchError(w, err)
		return
	}

	requestID := r.Header.Get("X-Request-ID")
	tenantID := tenant.OrAnonymous(r.Context())
	ctx := r.Context()

	// Token budget: tokens per minute, with a bucket sized in tokens. This is
	// deliberately independent from the request bucket (whose capacity is a
	// number of requests, not tokens).
	if h.limiter != nil && h.tokenAwareEnabled() {
		tokenRPM, tokenBurst := h.tokenLimits()
		estTokens := chatPromptTokens(req)
		if tokenRPM > 0 && tokenBurst > 0 {
			key := clientRateLimitKey(r) + ":tokens"
			if !h.limiter.AllowWithLimits(key, estTokens, tokenRPM, tokenBurst) {
				retryAfter := h.limiter.RetryAfterWithLimits(key, tokenRPM, tokenBurst)
				seconds := int64(retryAfter / time.Second)
				if seconds < 1 {
					seconds = 1
				}
				w.Header().Set("Retry-After", strconv.FormatInt(seconds, 10))
				writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "token budget exceeded, retry later")
				return
			}
		}
	}

	// Fase 7: cache lookup (only non-streaming 200 responses are cached)
	var cacheKey string
	var cacheTTL time.Duration
	var semanticVector []float32
	var semanticNamespace string
	cached, ttl, maxTTL := h.getCache()
	useCache := cached != nil && !req.Stream && r.Header.Get("X-Cache-Skip") != "true"
	recordCacheHit := func() {
		writer := h.ledgerWriter()
		if writer == nil {
			return
		}
		event := newUsageEvent(r, startedAt)
		event.Provider = "cache"
		event.Model = req.Model
		event.CacheHit = true
		writer.Record(event)
	}
	if useCache {
		cacheTTL = h.resolveCacheTTL(r, ttl, maxTTL)
		cacheKey = cache.BuildKeyForIdentity(req, r.Header.Get("Authorization"))
		if data, ok := cached.Get(cacheKey); ok {
			recordCacheHit()
			h.serveCacheHit(w, req, requestID, data)
			return
		}
		if semantic, ok := cached.(semanticVectorCache); ok {
			semanticNamespace = cache.BuildSemanticNamespace(req, r.Header.Get("Authorization"))
			data, vector, hit := semantic.LookupWithVector(ctx, semanticNamespace, cache.SemanticQuery(req))
			semanticVector = vector
			if hit {
				recordCacheHit()
				h.serveCacheHit(w, req, requestID, data)
				return
			}
		}
		metrics.CacheHits.WithLabelValues("miss").Inc()
	}

	budgetReservation, estimatedTokens, estimatedUSD, err := h.reserveChatBudget(tenantID, req)
	if err != nil {
		writeBudgetError(w, err)
		return
	}

	// OTEL span covers both branches: creating it after the streaming return
	// meant streamed requests were invisible to tracing.
	tracer := otel.Tracer("gateway.handler")
	ctx, span := tracer.Start(ctx, "chat.completions")
	span.SetAttributes(
		attribute.String("model", req.Model),
		attribute.String("request_id", requestID),
		attribute.Bool("stream", req.Stream),
	)
	defer span.End()

	if req.Stream {
		started, usage, effectiveModel, providerName := h.handleStream(w, r, req, requestID, ctx)
		span.SetAttributes(
			attribute.String("model.effective", effectiveModel),
			attribute.Int("tokens.prompt", usage.PromptTokens),
			attribute.Int("tokens.completion", usage.CompletionTokens),
		)
		tokens, usd := h.finishStreamBudget(tenantID, budgetReservation, started, usage, effectiveModel, estimatedTokens, estimatedUSD, providerName)
		if started {
			if writer := h.ledgerWriter(); writer != nil {
				event := newUsageEvent(r, startedAt)
				event.Provider = providerName
				event.Model = effectiveModel
				event.PromptTokens = usage.PromptTokens
				event.CompletionTokens = usage.CompletionTokens
				event.TotalTokens = tokens
				event.CostUSD = usd
				event.Stream = true
				writer.Record(event)
			}
		}
		return
	}
	budgetCommitted := false
	defer func() {
		if budgetReservation != nil && !budgetCommitted {
			budgetReservation.Cancel()
		}
	}()

	fetch, err := h.fetchChat(ctx, req, requestID, cached, cacheKey, cacheTTL, semanticNamespace, semanticVector, useCache)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		span.RecordError(err)
		if errors.Is(err, provider.ErrNoProvider) {
			h.log.Warn("unknown model",
				"model", req.Model,
				"request_id", requestID,
				"error", err,
			)
		} else {
			h.log.Error("dispatch failed",
				"model", req.Model,
				"request_id", requestID,
				"error", err,
			)
		}
		writeDispatchError(w, err)
		return
	}

	if !fetch.executed {
		// This request joined an in-flight miss. The leader already billed and
		// recorded metrics for the provider call; charging the reservation here
		// would double-count the tenant and the cost counters.
		if budgetReservation != nil {
			budgetReservation.Cancel()
			budgetCommitted = true
		}
		if fetch.coalesced {
			h.serveCoalesced(w, req, requestID, fetch.payload)
		} else {
			h.serveCacheHit(w, req, requestID, fetch.payload)
		}
		return
	}

	resp := fetch.response
	providerName := fetch.provider
	effectiveModel := fetch.model
	if effectiveModel == "" {
		effectiveModel = req.Model
	}
	span.SetAttributes(
		attribute.String("provider", providerName),
		attribute.String("model.effective", effectiveModel),
		attribute.Int("tokens.prompt", resp.Usage.PromptTokens),
		attribute.Int("tokens.completion", resp.Usage.CompletionTokens),
	)

	h.log.Info("chat completion",
		"model", req.Model,
		"model.effective", effectiveModel,
		"provider", providerName,
		"request_id", requestID,
		"prompt_tokens", resp.Usage.PromptTokens,
		"completion_tokens", resp.Usage.CompletionTokens,
	)

	// metrics + cache store
	metrics.ObserveTokens(providerName, resp.Usage.PromptTokens, resp.Usage.CompletionTokens)
	metrics.CircuitState.WithLabelValues(providerName).Set(float64(h.breakerFor(providerName).StateReadOnly()))
	actualUSD := 0.0
	if h.budgetMgr != nil {
		var pricingKnown bool
		actualUSD, pricingKnown = h.chatCostUSD(providerName, effectiveModel, resp.Usage)
		metrics.ObserveCost(providerName, h.registry.MetricModel(providerName, effectiveModel), actualUSD, pricingKnown)
		if budgetReservation != nil {
			if err := budgetReservation.CommitWithRetry(resp.Usage.TotalTokens, actualUSD, 3); err != nil {
				h.log.Warn("budget adjustment exceeded estimate", "tenant", tenantID, "error", err)
			}
			budgetCommitted = true
		}
	}
	if writer := h.ledgerWriter(); writer != nil {
		total := resp.Usage.TotalTokens
		if total == 0 {
			total = resp.Usage.PromptTokens + resp.Usage.CompletionTokens
		}
		event := newUsageEvent(r, startedAt)
		event.Provider = providerName
		event.Model = effectiveModel
		event.PromptTokens = resp.Usage.PromptTokens
		event.CompletionTokens = resp.Usage.CompletionTokens
		event.TotalTokens = total
		event.CostUSD = actualUSD
		writer.Record(event)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Gateway-Provider", providerName)
	if fetch.payload != nil {
		if useCache {
			w.Header().Set("X-Cache", "MISS")
			metrics.CacheSize.Set(float64(cached.Stats().Size))
		}
		_, _ = w.Write(fetch.payload)
		return
	}
	_ = json.NewEncoder(w).Encode(resp)
}

// resolveCacheTTL picks header override > configured TTL > default, then clamps
// against the configured maximum. Without the cap a client could pin an entry
// for a year with X-Cache-TTL=8760h.
func (h *Handler) resolveCacheTTL(r *http.Request, configured, max time.Duration) time.Duration {
	ttl := configured
	if ttlStr := r.Header.Get("X-Cache-TTL"); ttlStr != "" {
		if d, err := time.ParseDuration(ttlStr); err == nil && d > 0 {
			ttl = d
		}
	}
	if ttl <= 0 {
		ttl = defaultCacheTTL
	}
	return cache.ClampTTL(ttl, max)
}

// semanticVectorCache is the richer semantic cache API. LookupWithVector and
// SetSemanticVector share one embedding between miss and store; the narrow
// cache.SemanticLookup interface predates that optimization.
type semanticVectorCache interface {
	LookupWithVector(context.Context, string, string) ([]byte, []float32, bool)
	SetSemanticVector(context.Context, string, string, []float32, []byte, time.Duration)
}

// chatFetch is the result of a non-streaming dispatch, possibly shared through
// single-flight. Only the leader (executed=true) performs billing and metrics.
type chatFetch struct {
	response provider.ChatResponse
	provider string
	// model is the model actually sent upstream after fallback remapping. Cost
	// and ledger settlement must use it, not the client's requested model.
	model    string
	payload  []byte
	executed bool
	// coalesced means this request joined another caller's in-flight miss. It
	// is not a cache hit and must not be reported as one.
	coalesced bool
}

// fetchChat performs (or joins) the non-streaming provider call. Concurrent
// misses for the same cache key run the provider once; cacheable errors are
// never stored because the single-flight function returns an error instead of
// bytes and LoadOrStore propagates it.
func (h *Handler) fetchChat(ctx context.Context, req provider.ChatRequest, requestID string, c cache.Cache, key string, ttl time.Duration, semanticNamespace string, vector []float32, useCache bool) (chatFetch, error) {
	if c == nil || key == "" || !useCache {
		resp, name, model, err := h.dispatch(ctx, req, requestID)
		if err != nil {
			return chatFetch{}, err
		}
		return chatFetch{response: resp, provider: name, model: model, executed: true}, nil
	}

	var fetch chatFetch
	payload, hit, err := h.flight.LoadOrStore(c, key, ttl, func() ([]byte, error) {
		// This call is shared by every waiter, so it must not inherit the
		// leader's request context: a leader that disconnects would cancel the
		// provider call and turn every follower into a 499. Detach from that
		// cancellation while keeping request values (tracing, logging), and
		// enforce an explicit budget so the detached call cannot run forever.
		flightCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), singleFlightBudget)
		defer cancel()
		resp, name, model, dispatchErr := h.dispatch(flightCtx, req, requestID)
		if dispatchErr != nil {
			return nil, dispatchErr
		}
		data, marshalErr := json.Marshal(resp)
		if marshalErr != nil {
			return nil, marshalErr
		}
		fetch.executed = true
		fetch.response = resp
		fetch.provider = name
		fetch.model = model
		fetch.payload = data
		if semantic, ok := c.(semanticVectorCache); ok && len(vector) > 0 {
			semantic.SetSemanticVector(flightCtx, semanticNamespace, key, vector, data, ttl)
		}
		return data, nil
	})
	if err != nil {
		return chatFetch{}, err
	}
	fetch.payload = payload
	if fetch.executed {
		return fetch, nil
	}
	fetch.provider = "cache"
	if !hit {
		fetch.coalesced = true
	}
	_ = json.Unmarshal(payload, &fetch.response)
	fetch.model = fetch.response.Model
	return fetch, nil
}

// serveCoalesced serves a response produced by another caller's in-flight
// miss. Reporting it as X-Cache: HIT inflated the cache hit ratio (the follower
// never touched the cache) and misled clients about caching.
func (h *Handler) serveCoalesced(w http.ResponseWriter, req provider.ChatRequest, requestID string, data []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Cache", "COALESCED")
	w.Header().Set("X-Gateway-Provider", "cache")
	metrics.CacheHits.WithLabelValues("coalesced").Inc()
	h.log.Info("cache miss coalesced", "model", req.Model, "request_id", requestID)
	_, _ = w.Write(data)
}

func (h *Handler) serveCacheHit(w http.ResponseWriter, req provider.ChatRequest, requestID string, data []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Cache", "HIT")
	w.Header().Set("X-Gateway-Provider", "cache")
	metrics.CacheHits.WithLabelValues("hit").Inc()
	// RequestsTotal is owned by the Metrics middleware; incrementing it here
	// counted every cache hit twice.
	key := cache.BuildKey(req)
	if len(key) > 8 {
		key = key[:8]
	}
	h.log.Info("cache hit", "model", req.Model, "request_id", requestID, "cache_key", key)
	_, _ = w.Write(data)
}

func (h *Handler) reserveChatBudget(tenantID string, req provider.ChatRequest) (*budget.Reservation, int, float64, error) {
	if h.budgetMgr == nil {
		return nil, 0, 0, nil
	}
	tokens := chatPromptTokens(req)
	completionTokens := 0
	if max := req.EffectiveMaxTokens(); max != nil && *max > 0 {
		completionTokens = *max
	}
	tokens += completionTokens
	estimate, err := h.budgetMgr.EstimateChat(req.Model, tokens-completionTokens, completionTokens)
	if err != nil {
		return nil, 0, 0, err
	}
	usd := estimate.USD
	reservation, err := h.budgetMgr.Reserve(tenantID, tokens, usd)
	return reservation, tokens, usd, err
}

// finishStreamBudget settles the streaming reservation with provider-reported
// usage. When the provider never sent a usage block we commit the original
// estimate: the stream may have produced billable tokens, so cancelling would
// under-charge, and we have no better number to use. The warning is deliberate
// so this path is visible in production.
func (h *Handler) finishStreamBudget(tenantID string, reservation *budget.Reservation, started bool, usage provider.Usage, effectiveModel string, estimatedTokens int, estimatedUSD float64, providerName string) (int, float64) {
	if !started {
		if reservation != nil {
			reservation.Cancel()
		}
		return 0, 0
	}
	tokens := usage.TotalTokens
	usd := estimatedUSD
	if tokens > 0 {
		usd = 0
		if h.budgetMgr != nil {
			usd, _ = h.chatCostUSD(providerName, effectiveModel, usage)
		}
	} else {
		tokens = estimatedTokens
		h.log.Warn("stream ended without provider usage; committing reservation estimate",
			"tenant", tenantID,
			"model", effectiveModel,
			"estimated_tokens", estimatedTokens,
		)
	}
	if reservation != nil {
		if err := reservation.CommitWithRetry(tokens, usd, 3); err != nil {
			h.log.Warn("stream budget adjustment exceeded estimate", "tenant", tenantID, "error", err)
		}
	}
	return tokens, usd
}

// chatCostUSD prices chat usage, splitting provider cache reads and writes out
// of the prompt so they are billed at their catalog rates when defined.
// pricing.splitCacheTokens clamps the split to the prompt, so malformed
// provider details cannot underflow the uncached count.
func (h *Handler) chatCostUSD(providerName, model string, usage provider.Usage) (float64, bool) {
	if h.budgetMgr == nil {
		return 0, false
	}
	prompt := usage.PromptTokens
	if prompt == 0 && usage.TotalTokens > 0 {
		prompt = usage.TotalTokens - usage.CompletionTokens
		if prompt < 0 {
			prompt = 0
		}
	}
	cached, created := 0, 0
	if usage.PromptTokensDetails != nil {
		cached = usage.PromptTokensDetails.CachedTokens
		created = usage.PromptTokensDetails.CacheCreationTokens
	}
	estimate, err := h.budgetMgr.CostForChatWithCacheTokens(providerName, model, prompt, usage.CompletionTokens, cached, created)
	if err != nil {
		h.log.Warn("provider/model price unavailable; using fallback estimate", "provider", providerName, "model", model, "error", err)
		return h.budgetMgr.CostForTokens(usage.TotalTokens), false
	}
	return estimate.USD, estimate.Known
}

// withStreamUsage forces stream_options.include_usage on the upstream request
// without mutating a caller-owned option struct.
func withStreamUsage(req provider.ChatRequest) provider.ChatRequest {
	if req.StreamOptions == nil {
		req.StreamOptions = &provider.StreamOptions{IncludeUsage: true}
		return req
	}
	options := *req.StreamOptions
	options.IncludeUsage = true
	req.StreamOptions = &options
	return req
}

func chatPromptTokens(req provider.ChatRequest) int {
	chars := 0
	for _, message := range req.Messages {
		chars += len(message.Text())
	}
	if len(req.Tools) > 0 {
		if data, err := json.Marshal(req.Tools); err == nil {
			chars += len(data)
		}
	}
	return ratelimit.EstimateTokens(chars)
}

func writeBudgetError(w http.ResponseWriter, err error) {
	if errors.Is(err, budget.ErrUnavailable) {
		writeError(w, http.StatusServiceUnavailable, "budget_unavailable", "budget service temporarily unavailable")
		return
	}
	if errors.Is(err, pricing.ErrUnknownPrice) {
		writeError(w, http.StatusServiceUnavailable, "pricing_unavailable", "provider/model price is not configured")
		return
	}
	writeError(w, http.StatusTooManyRequests, "insufficient_quota", err.Error())
}

// handleStream proxies SSE and reports whether the response had started, the
// last provider-reported usage, and the model actually sent upstream (after
// fallback remapping). Billing must use that model, not the one the client
// asked for.
func (h *Handler) handleStream(w http.ResponseWriter, r *http.Request, req provider.ChatRequest, requestID string, ctx context.Context) (started bool, usage provider.Usage, effectiveModel string, providerName string) {
	primary, err := h.registry.ResolveForChat(req.Model, capability.ChatRequirements(req))
	if err != nil {
		writeDispatchError(w, err)
		return false, usage, req.Model, providerName
	}
	effectiveModel = req.Model

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "server_error", "streaming not supported")
		return false, usage, effectiveModel, providerName
	}

	// Billing needs the provider's real completion count. Without an explicit
	// usage request OpenAI streams no usage block, so the budget would settle
	// on the prompt + max_tokens estimate (or prompt-only) instead of what the
	// model generated. Ask upstream; clients see the normal usage chunk.
	if h.budgetMgr != nil {
		req = withStreamUsage(req)
	}

	session, err := h.openStream(ctx, req, primary, requestID)
	if err != nil {
		metrics.ProviderErrors.WithLabelValues(primary.Name(), providerErrorCode(err)).Inc()
		propagateRetryAfter(w, err)
		writeDispatchError(w, err)
		return false, usage, effectiveModel, providerName
	}
	defer session.cancel()
	effectiveModel = session.model
	providerName = session.provider.Name()

	// The breaker permission acquired by openStream stays held until the
	// stream reaches a terminal outcome. Settling on the first chunk (the
	// previous behaviour) hid every post-header failure: a provider that
	// returns headers plus one chunk and then dies never opened its circuit.
	outcome := streamOutcomeRelease
	defer func() { settleStreamOutcome(session.breaker, outcome) }()

	streamStart := time.Now()
	defer func() {
		metrics.StreamDuration.WithLabelValues(session.provider.Name()).Observe(time.Since(streamStart).Seconds())
		if usage.TotalTokens > 0 || usage.PromptTokens > 0 {
			metrics.ObserveTokens(session.provider.Name(), usage.PromptTokens, usage.CompletionTokens)
			if h.budgetMgr != nil {
				usd, known := h.chatCostUSD(session.provider.Name(), effectiveModel, usage)
				metrics.ObserveCost(session.provider.Name(), h.registry.MetricModel(session.provider.Name(), effectiveModel), usd, known)
			}
		}
	}()

	rc := http.NewResponseController(w)
	// http.Server.WriteTimeout caps ordinary responses. A rolling deadline lets
	// a live stream last as long as it keeps producing chunks, while a client
	// that stops reading is disconnected instead of pinning the provider.
	extendDeadline := func() error {
		err := rc.SetWriteDeadline(time.Now().Add(streamWriteTimeout))
		if errors.Is(err, http.ErrNotSupported) {
			return nil
		}
		return err
	}
	defer func() { _ = rc.SetWriteDeadline(time.Time{}) }()
	// Install the deadline before committing SSE headers. Returning here with
	// no status made net/http commit an implicit empty 200, which clients read
	// as a successful completion.
	if err := extendDeadline(); err != nil {
		h.log.Error("cannot set stream write deadline", "provider", session.provider.Name(), "request_id", requestID, "error", err)
		writeError(w, http.StatusInternalServerError, "server_error", "cannot configure stream write deadline")
		return false, usage, effectiveModel, providerName
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	// Reverse proxies buffer text/event-stream unless told otherwise, which
	// turns a token stream into one delayed response.
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("X-Gateway-Provider", session.provider.Name())

	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	var buf bytes.Buffer
	writeEvent := func(event string, payload []byte) error {
		buf.Reset()
		if event != "" {
			buf.WriteString("event: ")
			buf.WriteString(event)
			buf.WriteByte('\n')
		}
		buf.WriteString("data: ")
		buf.Write(payload)
		buf.WriteString("\n\n")
		// One Write per event: three writes per chunk could interleave with a
		// concurrent writer and produce malformed SSE.
		if err := extendDeadline(); err != nil {
			return err
		}
		if _, err := w.Write(buf.Bytes()); err != nil {
			return err
		}
		flusher.Flush()
		return nil
	}
	writeChunk := func(chunk provider.StreamChunk) error {
		data, marshalErr := json.Marshal(chunk)
		if marshalErr != nil {
			return marshalErr
		}
		return writeEvent("", data)
	}

	terminal := false
	ttftRecorded := false
	recordTTFT := func() {
		if ttftRecorded {
			return
		}
		ttftRecorded = true
		metrics.StreamTTFT.WithLabelValues(session.provider.Name()).Observe(time.Since(streamStart).Seconds())
	}
	observeChunk := func(chunk provider.StreamChunk) {
		if chunk.Usage != nil {
			usage = *chunk.Usage
			terminal = true
		}
		for _, choice := range chunk.Choices {
			if choice.FinishReason != nil {
				terminal = true
			}
		}
	}

	// A provider may hold the connection open without sending anything after
	// the headers. Bound the gap between events; OpenStream already bounded the
	// wait for the first one.
	_, idleTimeout := h.getStreamTimeouts()
	idleTimer := time.NewTimer(idleTimeout)
	defer idleTimer.Stop()
	resetIdle := func() {
		if !idleTimer.Stop() {
			select {
			case <-idleTimer.C:
			default:
			}
		}
		idleTimer.Reset(idleTimeout)
	}

	if session.first != nil {
		observeChunk(*session.first)
		if err := writeChunk(*session.first); err != nil {
			outcome = streamOutcomeCancel
			return true, usage, effectiveModel, providerName
		}
		recordTTFT()
		resetIdle()
	}

	for session.ch != nil || session.errCh != nil {
		select {
		case chunk, ok := <-session.ch:
			if !ok {
				session.ch = nil
				continue
			}
			observeChunk(chunk)
			if err := writeChunk(chunk); err != nil {
				outcome = streamOutcomeCancel
				return true, usage, effectiveModel, providerName
			}
			recordTTFT()
			resetIdle()
		case streamErr, ok := <-session.errCh:
			if !ok {
				session.errCh = nil
				continue
			}
			if streamErr == nil {
				continue
			}
			if errors.Is(streamErr, context.Canceled) || ctx.Err() != nil {
				outcome = streamOutcomeCancel
				return true, usage, effectiveModel, providerName
			}
			outcome = streamOutcomeFailure
			metrics.ProviderErrors.WithLabelValues(session.provider.Name(), providerErrorCode(streamErr)).Inc()
			h.log.Error("stream provider error", "provider", session.provider.Name(), "request_id", requestID, "error", streamErr)
			// Emit the OpenAI error event but never [DONE]: [DONE] means the
			// completion finished, and a client that sees it after a truncation
			// records a successful, incomplete answer.
			payload, _ := json.Marshal(errorEnvelope{Error: errorBody{
				Message: sanitizeUpstreamMessage(streamErr.Error()),
				Type:    "provider_error",
				Code:    providerErrorCode(streamErr),
			}})
			_ = writeEvent("error", payload)
			session.cancel()
			return true, usage, effectiveModel, providerName
		case <-idleTimer.C:
			metrics.ProviderErrors.WithLabelValues(session.provider.Name(), "timeout").Inc()
			h.log.Error("stream idle timeout", "provider", session.provider.Name(), "request_id", requestID, "idle_timeout", idleTimeout)
			payload, _ := json.Marshal(errorEnvelope{Error: errorBody{
				Message: "upstream stream idle timeout",
				Type:    "provider_error",
				Code:    "stream_timeout",
			}})
			_ = writeEvent("error", payload)
			session.cancel()
			outcome = streamOutcomeFailure
			return true, usage, effectiveModel, providerName
		case <-ctx.Done():
			outcome = streamOutcomeCancel
			session.cancel()
			return true, usage, effectiveModel, providerName
		}
	}

	if !terminal {
		// Upstream closed without finish_reason or usage: this is a truncated
		// stream, not a successful empty completion.
		err := &provider.ProviderError{
			ProviderName: session.provider.Name(),
			Message:      provider.ErrStreamTruncated.Error(),
			Retryable:    false,
		}
		metrics.ProviderErrors.WithLabelValues(session.provider.Name(), providerErrorCode(err)).Inc()
		h.log.Error("stream truncated before terminal event", "provider", session.provider.Name(), "request_id", requestID)
		payload, _ := json.Marshal(errorEnvelope{Error: errorBody{
			Message: err.Message,
			Type:    "provider_error",
			Code:    "stream_truncated",
		}})
		_ = writeEvent("error", payload)
		outcome = streamOutcomeFailure
		return true, usage, effectiveModel, providerName
	}

	_ = writeEvent("", []byte("[DONE]"))
	outcome = streamOutcomeSuccess
	h.log.Info("stream completed", "model", req.Model, "model.effective", effectiveModel, "provider", session.provider.Name(), "request_id", requestID)
	return true, usage, effectiveModel, providerName
}

// providerErrorCode derives a stable metric/error code from a provider error.
func providerErrorCode(err error) string {
	var pe *provider.ProviderError
	if errors.As(err, &pe) {
		if pe.StatusCode > 0 {
			return strconv.Itoa(pe.StatusCode)
		}
		if errors.Is(err, provider.ErrStreamTruncated) || pe.Message == provider.ErrStreamTruncated.Error() {
			return "stream_truncated"
		}
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	return "provider_error"
}

type streamSession struct {
	provider provider.Provider
	model    string
	ch       <-chan provider.StreamChunk
	errCh    <-chan error
	first    *provider.StreamChunk
	cancel   context.CancelFunc
	// breaker is the permission acquired for this provider in openStream. It
	// stays held for the whole stream and is settled once at the terminal
	// outcome, not when the first chunk arrives.
	breaker *resilience.Breaker
}

// streamOutcome is how a stream ended, from the provider-health perspective.
type streamOutcome int

const (
	// streamOutcomeRelease means the failure was local or caused by the
	// client, so it says nothing about provider health.
	streamOutcomeRelease streamOutcome = iota
	streamOutcomeSuccess
	streamOutcomeFailure
	streamOutcomeCancel
)

func settleStreamOutcome(b *resilience.Breaker, outcome streamOutcome) {
	if b == nil {
		return
	}
	switch outcome {
	case streamOutcomeSuccess:
		b.RecordSuccess()
	case streamOutcomeFailure:
		b.RecordFailure()
	case streamOutcomeCancel:
		b.RecordCancel()
	default:
		b.Release()
	}
}

// openStream waits for the first upstream event before committing the HTTP
// response. That makes retryable early stream failures eligible for the same
// fallback chain as non-streaming requests; once bytes are sent, a stream
// cannot be transparently moved to another provider.
func (h *Handler) openStream(ctx context.Context, req provider.ChatRequest, primary provider.Provider, requestID string) (*streamSession, error) {
	providers := []provider.Provider{primary}
	for _, name := range h.getFallbackChain() {
		if name == primary.Name() {
			continue
		}
		if p, ok := h.registry.Get(name); ok {
			providers = append(providers, p)
		}
	}

	var lastNonTimeoutErr error
	firstChunkTimedOut := false
	reqs := capability.ChatRequirements(req)
	for i, p := range providers {
		b := h.breakerFor(p.Name())
		if !b.Allow() {
			h.log.Warn("stream circuit open, skipping provider", "provider", p.Name(), "request_id", requestID)
			continue
		}
		mapped := req
		if i > 0 {
			capable := false
			mapped, capable = h.registry.RemapForFallbackWithCapabilities(req, p, reqs)
			if !capable {
				_, missing := h.registry.Supports(p.Name(), req.Model, reqs)
				metrics.CapabilityMismatches.WithLabelValues(p.Name(), capabilityName(missing), "fallback_skipped").Inc()
				h.log.Warn("stream fallback skipped: no model preserves the required capabilities",
					"provider", p.Name(),
					"model", req.Model,
					"request_id", requestID,
					"missing_capabilities", missing,
				)
				b.Release()
				continue
			}
		}
		streamCtx, cancel := context.WithCancel(ctx)
		ch, errCh := p.SendStream(streamCtx, mapped)
		// The provider accepted the request; bound the wait for its first event
		// so a headers-then-stall upstream cannot pin the handler forever.
		firstChunkTimeout, _ := h.getStreamTimeouts()
		firstCtx, firstCancel := context.WithTimeout(streamCtx, firstChunkTimeout)
		first, err := firstStreamChunk(firstCtx, p.Name(), ch, errCh)
		firstCancel()
		if err != nil {
			cancel()
			// The caller's context ending is a client cancellation, not a
			// provider failure: no fallback would reach the client anyway.
			if ctx.Err() != nil {
				h.settleStreamFailure(b, err)
				return nil, err
			}
			// A provider that accepted the request and then stalled past its
			// own first-chunk deadline is unhealthy. Record it as a retryable
			// provider failure so the breaker opens and the fallback runs;
			// treating it as a cancellation hid both.
			if errors.Is(err, context.DeadlineExceeded) {
				timeoutErr := &provider.ProviderError{
					ProviderName: p.Name(),
					Message:      "upstream first-chunk timeout",
					Retryable:    true,
				}
				firstChunkTimedOut = true
				h.settleStreamFailure(b, timeoutErr)
				h.log.Warn("stream provider timed out before first chunk, trying fallback", "provider", p.Name(), "request_id", requestID)
				continue
			}
			h.settleStreamFailure(b, err)
			if !provider.IsRetryable(err) {
				return nil, err
			}
			lastNonTimeoutErr = err
			h.log.Warn("stream provider failed before first chunk, trying fallback", "provider", p.Name(), "request_id", requestID, "error", err)
			continue
		}
		return &streamSession{provider: p, model: mapped.Model, ch: ch, errCh: errCh, first: first, cancel: cancel, breaker: b}, nil
	}
	// Every candidate that produced an error before its first chunk timed out:
	// report a gateway timeout rather than the last provider-level error. A
	// non-timeout failure is more specific and wins, matching the previous
	// contract for stream setup errors.
	if lastNonTimeoutErr != nil {
		return nil, lastNonTimeoutErr
	}
	if firstChunkTimedOut {
		return nil, fmt.Errorf("upstream first-chunk timeout: %w", context.DeadlineExceeded)
	}
	return nil, fmt.Errorf("all providers failed for streaming model %q", req.Model)
}

// settleStreamFailure only feeds the breaker for failures that say something
// about provider health: retryable upstream errors. A client cancellation or a
// 4xx is not the provider's fault and must not open its circuit.
func (h *Handler) settleStreamFailure(b *resilience.Breaker, err error) {
	if b == nil || err == nil {
		return
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		b.RecordCancel()
		return
	}
	if provider.IsRetryable(err) {
		b.RecordFailure()
		return
	}
	b.Release()
}

// firstStreamChunk waits for either the first chunk or an early error. Closing
// both channels without producing a single chunk is a truncated stream, not a
// successful empty completion.
func firstStreamChunk(ctx context.Context, providerName string, ch <-chan provider.StreamChunk, errCh <-chan error) (*provider.StreamChunk, error) {
	for ch != nil || errCh != nil {
		select {
		case chunk, ok := <-ch:
			if !ok {
				ch = nil
				continue
			}
			return &chunk, nil
		case err, ok := <-errCh:
			if !ok {
				errCh = nil
				continue
			}
			if err != nil {
				return nil, err
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return nil, &provider.ProviderError{
		ProviderName: providerName,
		Message:      provider.ErrStreamTruncated.Error(),
		Retryable:    false,
	}
}

// dispatch sends req to the provider that owns req.Model with retry, circuit breaker and hedge.
// If primary returns retryable error, it tries each fallback in chain, remapping model via aliases.
func (h *Handler) dispatch(ctx context.Context, req provider.ChatRequest, requestID string) (provider.ChatResponse, string, string, error) {
	var lastErr error
	var primaryErr error
	reqs := capability.ChatRequirements(req)
	primary, err := h.registry.ResolveForChat(req.Model, reqs)
	if err != nil {
		return provider.ChatResponse{}, "", "", err
	}

	attempted := map[string]bool{primary.Name(): true}

	// circuit check
	if b := h.breakerFor(primary.Name()); !b.Allow() {
		h.log.Warn("circuit open, skipping primary", "provider", primary.Name(), "request_id", requestID, "state", b.StateReadOnly().String())
	} else {
		resp, err := h.sendWithRetry(ctx, primary, req)
		if err == nil {
			h.breakerFor(primary.Name()).RecordSuccess()
			return resp, primary.Name(), req.Model, nil
		}
		lastErr = err
		settleBreakerFailure(h.breakerFor(primary.Name()), err)
		if !provider.IsRetryable(err) {
			return provider.ChatResponse{}, "", "", err
		}
		// Keep the outage that triggered the fallback. A later fallback may
		// fail while translating the request (unsupported sampling hint) or
		// choosing a model; that says nothing about the primary and must not
		// turn its 5xx into a client-facing 400.
		primaryErr = err
		h.log.Warn("primary provider failed, attempting fallback",
			"provider", primary.Name(),
			"model", req.Model,
			"request_id", requestID,
			"error", err,
		)
	}

	// hedge: if enabled and at least 2 fallbacks, race first fallback after delay
	hedgeCfg := h.getHedgeConfig()
	fallbackChain := h.getFallbackChain()
	if hedgeCfg.Enabled && len(fallbackChain) > 1 {
		resp, name, model, hedgeAttempted, hedgeErr := h.dispatchHedge(ctx, req, requestID, primary.Name(), reqs)
		for providerName := range hedgeAttempted {
			attempted[providerName] = true
		}
		if hedgeErr == nil {
			return resp, name, model, nil
		}
		if !errors.Is(hedgeErr, errHedgeUnavailable) {
			// Keep the real hedge failure instead of masking it with the
			// generic "all providers failed" error below.
			lastErr = hedgeErr
		}
	}

	for _, name := range fallbackChain {
		if attempted[name] {
			continue
		}
		if name == primary.Name() {
			continue
		}
		fallback, ok := h.registry.Get(name)
		if !ok {
			continue
		}
		attempted[name] = true
		fallbackBreaker := h.breakerFor(fallback.Name())
		if !fallbackBreaker.Allow() {
			h.log.Warn("circuit open, skipping fallback", "provider", fallback.Name(), "request_id", requestID, "state", fallbackBreaker.StateReadOnly().String())
			continue
		}
		mappedReq, capable := h.registry.RemapForFallbackWithCapabilities(req, fallback, reqs)
		if !capable {
			// The probe permission was already consumed by Allow above. A
			// capability mismatch is not a provider failure, so release it or
			// the breaker stays wedged in half-open until OpenTimeout.
			fallbackBreaker.Release()
			_, missing := h.registry.Supports(fallback.Name(), req.Model, reqs)
			metrics.CapabilityMismatches.WithLabelValues(fallback.Name(), capabilityName(missing), "fallback_skipped").Inc()
			h.log.Warn("fallback skipped: no model preserves the required capabilities",
				"provider", fallback.Name(),
				"model", req.Model,
				"request_id", requestID,
				"missing_capabilities", missing,
			)
			continue
		}
		resp, err := h.sendWithRetry(ctx, fallback, mappedReq)
		if err == nil {
			h.breakerFor(fallback.Name()).RecordSuccess()
			h.log.Info("fallback succeeded",
				"provider", fallback.Name(),
				"model", mappedReq.Model,
				"request_id", requestID,
			)
			return resp, fallback.Name(), mappedReq.Model, nil
		}
		lastErr = err
		settleBreakerFailure(h.breakerFor(fallback.Name()), err)
		h.log.Warn("fallback provider failed",
			"provider", fallback.Name(),
			"request_id", requestID,
			"error", err,
		)
		if !provider.IsRetryable(err) {
			// non-retryable, but continue to next fallback (may still succeed with different model)
			continue
		}
	}

	if lastErr != nil {
		if primaryErr != nil && isFallbackChoiceFailure(lastErr) {
			return provider.ChatResponse{}, "", "", primaryErr
		}
		return provider.ChatResponse{}, "", "", lastErr
	}
	return provider.ChatResponse{}, "", "", fmt.Errorf("all providers failed for model %q", req.Model)
}

// isFallbackChoiceFailure reports errors raised while adapting the request for
// a fallback (translation or capability selection), not while the fallback
// provider served it. These are consequences of the fallback attempt, so they
// must not mask the primary failure that triggered it.
func isFallbackChoiceFailure(err error) bool {
	var te *translate.Error
	if errors.As(err, &te) {
		return true
	}
	var ce *capability.MismatchError
	return errors.As(err, &ce)
}

// capabilityName picks the first missing capability for a bounded metric
// label. The full list is logged, not used as a label (cardinality).
func capabilityName(missing []string) string {
	if len(missing) == 0 {
		return "unknown"
	}
	return missing[0]
}

// settleBreakerFailure settles a breaker permission using provider-health semantics.
func settleBreakerFailure(b *resilience.Breaker, err error) {
	if b == nil || err == nil {
		return
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		b.RecordCancel()
		return
	}
	if provider.IsRetryable(err) {
		b.RecordFailure()
		return
	}
	// Client errors (400/404/422) and non-retryable provider rejections do not
	// indicate an unhealthy provider.
	b.Release()
}

func (h *Handler) sendWithRetry(ctx context.Context, p provider.Provider, req provider.ChatRequest) (provider.ChatResponse, error) {
	var resp provider.ChatResponse
	var lastErr error
	retryCfg := h.getRetryConfig()
	err := resilience.Do(ctx, retryCfg, provider.IsRetryable, func() error {
		var err error
		resp, err = p.Send(ctx, req)
		lastErr = err
		return err
	})
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return provider.ChatResponse{}, ctxErr
		}
		if lastErr != nil {
			return provider.ChatResponse{}, lastErr
		}
		return provider.ChatResponse{}, err
	}
	return resp, nil
}

// dispatchHedge races the first two fallback candidates that are not already
// open. Candidates are selected by a read-only state check; Allow() is only
// called by the branch that actually runs, so mere participation in the
// selection cannot consume half-open probe permissions.
func (h *Handler) dispatchHedge(ctx context.Context, req provider.ChatRequest, requestID, primaryName string, reqs capability.Requirements) (provider.ChatResponse, string, string, map[string]bool, error) {
	fallbackChain := h.getFallbackChain()
	hedgeCfg := h.getHedgeConfig()
	var candidates []provider.Provider
	for _, name := range fallbackChain {
		if name == primaryName {
			continue
		}
		if p, ok := h.registry.Get(name); ok {
			if h.breakerFor(p.Name()).StateReadOnly() == resilience.StateOpen {
				continue
			}
			if _, capable := h.registry.RemapForFallbackWithCapabilities(req, p, reqs); !capable {
				continue
			}
			candidates = append(candidates, p)
		}
		if len(candidates) == 2 {
			break
		}
	}
	if len(candidates) < 2 {
		return provider.ChatResponse{}, "", "", nil, errHedgeUnavailable
	}
	h.log.Info("hedge enabled, racing fallbacks", "request_id", requestID, "p1", candidates[0].Name(), "p2", candidates[1].Name())

	hedgeTimeout := hedgeCfg.Timeout
	if hedgeTimeout <= 0 {
		hedgeTimeout = defaultHedgeTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, hedgeTimeout)
	defer cancel()

	type hedgeResult struct {
		response provider.ChatResponse
		provider string
		model    string
	}

	var ranMu sync.Mutex
	attempted := make(map[string]bool, 2)
	markRan := func(name string) {
		ranMu.Lock()
		attempted[name] = true
		ranMu.Unlock()
	}

	run := func(branchCtx context.Context, candidate provider.Provider) (any, error) {
		markRan(candidate.Name())
		breaker := h.breakerFor(candidate.Name())
		if !breaker.Allow() {
			return nil, &provider.ProviderError{
				ProviderName: candidate.Name(),
				Message:      "circuit open",
				Retryable:    true,
			}
		}
		mapped, capable := h.registry.RemapForFallbackWithCapabilities(req, candidate, reqs)
		if !capable {
			breaker.Release()
			return nil, errHedgeUnavailable
		}
		resp, err := h.sendWithRetry(branchCtx, candidate, mapped)
		if err == nil {
			breaker.RecordSuccess()
			return hedgeResult{response: resp, provider: candidate.Name(), model: mapped.Model}, nil
		}
		settleBreakerFailure(breaker, err)
		return nil, err
	}

	val, err := resilience.DoHedgeContext(ctx, hedgeCfg.Delay,
		func(branchCtx context.Context) (any, error) { return run(branchCtx, candidates[0]) },
		func(branchCtx context.Context) (any, error) { return run(branchCtx, candidates[1]) },
	)
	// Snapshot under the lock: a losing branch may still mark itself after the
	// winner returns, and returning the live map would race with that write.
	snapshot := func() map[string]bool {
		ranMu.Lock()
		defer ranMu.Unlock()
		out := make(map[string]bool, len(attempted))
		for name := range attempted {
			out[name] = true
		}
		return out
	}
	if err != nil {
		return provider.ChatResponse{}, "", "", snapshot(), err
	}
	if result, ok := val.(hedgeResult); ok {
		return result.response, result.provider, result.model, snapshot(), nil
	}
	return provider.ChatResponse{}, "", "", snapshot(), errors.New("hedge returned no result")
}
