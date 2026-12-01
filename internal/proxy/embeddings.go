package proxy

import (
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
	"github.com/Francisco-cor/LLM-API-Gateway/internal/ledger"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/metrics"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/provider"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/ratelimit"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/resilience"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/tenant"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
)

// EmbeddingsHandler serves POST /v1/embeddings (OpenAI-compatible).
// It routes to the provider that owns the requested embedding model and falls
// back on retryable errors, translating Gemini embedContent format.
// Supports hot-reload via mutex-protected fallbackChain.
type EmbeddingsHandler struct {
	registry *Registry
	log      *slog.Logger

	mu            sync.RWMutex
	fallbackChain []string
	limiter       ratelimit.Backend
	overrides     *ratelimit.OverrideStore
	tokenAware    bool
	tokenRPM      int
	tokenBurst    int
	retryCfg      resilience.RetryConfig
	circuitCfg    resilience.CircuitConfig
	circuits      map[string]*resilience.Breaker
	circuitsMu    sync.RWMutex
	budgetMgr     *budget.Manager
	cache         cache.Cache
	cacheTTL      time.Duration
	cacheMaxTTL   time.Duration
	ledger        *ledger.Writer
}

func NewEmbeddingsHandler(registry *Registry, fallbackChain []string, log *slog.Logger) *EmbeddingsHandler {
	return NewEmbeddingsHandlerWithRateLimit(registry, fallbackChain, log, nil, nil, false)
}

func NewEmbeddingsHandlerWithRateLimit(registry *Registry, fallbackChain []string, log *slog.Logger, limiter ratelimit.Backend, overrides *ratelimit.OverrideStore, tokenAware bool) *EmbeddingsHandler {
	return NewEmbeddingsHandlerWithResilienceAndBudget(registry, fallbackChain, log, limiter, overrides, tokenAware, resilience.DefaultRetryConfig(), resilience.DefaultCircuitConfig(), nil)
}

func NewEmbeddingsHandlerWithResilienceAndBudget(registry *Registry, fallbackChain []string, log *slog.Logger, limiter ratelimit.Backend, overrides *ratelimit.OverrideStore, tokenAware bool, retryCfg resilience.RetryConfig, circuitCfg resilience.CircuitConfig, budgetMgr *budget.Manager) *EmbeddingsHandler {
	return NewEmbeddingsHandlerWithCache(registry, fallbackChain, log, limiter, overrides, tokenAware, retryCfg, circuitCfg, budgetMgr, nil, 0)
}

func NewEmbeddingsHandlerWithCache(registry *Registry, fallbackChain []string, log *slog.Logger, limiter ratelimit.Backend, overrides *ratelimit.OverrideStore, tokenAware bool, retryCfg resilience.RetryConfig, circuitCfg resilience.CircuitConfig, budgetMgr *budget.Manager, c cache.Cache, ttl time.Duration) *EmbeddingsHandler {
	circuits := make(map[string]*resilience.Breaker)
	for _, p := range registry.All() {
		circuits[p.Name()] = resilience.NewBreaker(circuitCfg)
	}
	return &EmbeddingsHandler{
		registry:      registry,
		fallbackChain: append([]string(nil), fallbackChain...),
		log:           log,
		limiter:       limiter,
		overrides:     overrides,
		tokenAware:    tokenAware,
		retryCfg:      retryCfg,
		circuitCfg:    circuitCfg,
		circuits:      circuits,
		budgetMgr:     budgetMgr,
		cache:         c,
		cacheTTL:      ttl,
		cacheMaxTTL:   defaultCacheMaxTTL,
	}
}

func (h *EmbeddingsHandler) SetCache(c cache.Cache, ttl time.Duration) {
	h.mu.Lock()
	h.cache = c
	h.cacheTTL = ttl
	h.mu.Unlock()
}

// SetCacheMaxTTL bounds caller-supplied X-Cache-TTL for embeddings. main should
// wire it alongside Handler.SetCacheMaxTTL.
func (h *EmbeddingsHandler) SetCacheMaxTTL(max time.Duration) {
	h.mu.Lock()
	h.cacheMaxTTL = max
	h.mu.Unlock()
}

// SetLedger installs the append-only usage ledger. A nil writer disables it.
func (h *EmbeddingsHandler) SetLedger(writer *ledger.Writer) {
	h.mu.Lock()
	h.ledger = writer
	h.mu.Unlock()
}

func (h *EmbeddingsHandler) ledgerWriter() *ledger.Writer {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.ledger
}

func (h *EmbeddingsHandler) getCache() (cache.Cache, time.Duration, time.Duration) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	// A non-positive max disables the X-Cache-TTL cap, matching the chat
	// handler and cache.ClampTTL. The 24h default is set by the constructor.
	return h.cache, h.cacheTTL, h.cacheMaxTTL
}

func (h *EmbeddingsHandler) SetFallbackChain(chain []string) {
	h.mu.Lock()
	h.fallbackChain = append([]string(nil), chain...)
	h.mu.Unlock()
}

func (h *EmbeddingsHandler) getFallbackChain() []string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return append([]string(nil), h.fallbackChain...)
}

// SetTokenLimits updates the token-per-minute bucket for embeddings.
func (h *EmbeddingsHandler) SetTokenLimits(tokensPerMinute, tokenBurst int) {
	h.mu.Lock()
	h.tokenRPM = tokensPerMinute
	h.tokenBurst = tokenBurst
	h.mu.Unlock()
}

func (h *EmbeddingsHandler) tokenLimits() (int, int) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.tokenRPM, h.tokenBurst
}

func (h *EmbeddingsHandler) SetTokenAware(enabled bool) {
	h.mu.Lock()
	h.tokenAware = enabled
	h.mu.Unlock()
}

func (h *EmbeddingsHandler) tokenAwareEnabled() bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.tokenAware
}

func (h *EmbeddingsHandler) SetResilience(retryCfg resilience.RetryConfig, circuitCfg resilience.CircuitConfig) {
	h.mu.Lock()
	h.retryCfg = retryCfg
	h.circuitCfg = circuitCfg
	h.mu.Unlock()
	h.circuitsMu.Lock()
	defer h.circuitsMu.Unlock()
	for name, breaker := range h.circuits {
		breaker.UpdateConfig(circuitCfg)
		if _, ok := h.registry.Get(name); !ok {
			delete(h.circuits, name)
		}
	}
	for _, p := range h.registry.All() {
		if _, ok := h.circuits[p.Name()]; !ok {
			h.circuits[p.Name()] = resilience.NewBreaker(circuitCfg)
		}
	}
}

func (h *EmbeddingsHandler) getRetryConfig() resilience.RetryConfig {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.retryCfg
}

func (h *EmbeddingsHandler) breakerFor(name string) *resilience.Breaker {
	h.circuitsMu.RLock()
	b := h.circuits[name]
	h.circuitsMu.RUnlock()
	if b != nil {
		return b
	}
	h.circuitsMu.Lock()
	defer h.circuitsMu.Unlock()
	if b = h.circuits[name]; b == nil {
		h.mu.RLock()
		circuitCfg := h.circuitCfg
		h.mu.RUnlock()
		b = resilience.NewBreaker(circuitCfg)
		h.circuits[name] = b
	}
	return b
}

func (h *EmbeddingsHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	startedAt := time.Now()
	tenantID := tenant.OrAnonymous(r.Context())
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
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
	var req provider.EmbeddingRequest
	if err := decodeSingleJSON(body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid JSON body: "+err.Error())
		return
	}
	if req.Model == "" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", `"model" field is required`)
		return
	}
	if req.Input == nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", `"input" field is required`)
		return
	}
	// normalize input check: empty string or empty array
	switch v := req.Input.(type) {
	case string:
		if v == "" {
			writeError(w, http.StatusBadRequest, "invalid_request_error", `"input" must be non-empty`)
			return
		}
	case []any:
		if len(v) == 0 {
			writeError(w, http.StatusBadRequest, "invalid_request_error", `"input" must be non-empty`)
			return
		}
	case []string:
		if len(v) == 0 {
			writeError(w, http.StatusBadRequest, "invalid_request_error", `"input" must be non-empty`)
			return
		}
	}
	if !h.supportsEncodingFormat(req) {
		writeErrorWithDetails(w, http.StatusBadRequest, "invalid_request_error", "unsupported_parameter",
			fmt.Sprintf("encoding_format %q is not supported by this provider", req.EncodingFormat), "encoding_format")
		return
	}

	var cacheKey string
	var cacheTTL time.Duration
	cached, ttl, maxTTL := h.getCache()
	useCache := cached != nil && r.Header.Get("X-Cache-Skip") != "true"
	if useCache {
		cacheTTL = h.resolveCacheTTL(r, ttl, maxTTL)
		cacheKey = cache.BuildEmbeddingKeyForIdentity(req, r.Header.Get("Authorization"))
		if data, ok := cached.Get(cacheKey); ok {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Cache", "HIT")
			w.Header().Set("X-Gateway-Provider", "cache")
			metrics.CacheHits.WithLabelValues("hit").Inc()
			metrics.CacheSize.Set(float64(cached.Stats().Size))
			if writer := h.ledgerWriter(); writer != nil {
				event := newUsageEvent(r, startedAt)
				event.Provider = "cache"
				event.Model = req.Model
				event.CacheHit = true
				writer.Record(event)
			}
			_, _ = w.Write(data)
			return
		}
		metrics.CacheHits.WithLabelValues("miss").Inc()
	}
	if h.limiter != nil && h.tokenAwareEnabled() {
		tokenRPM, tokenBurst := h.tokenLimits()
		estTokens := ratelimit.EstimateTokens(embeddingInputChars(req.Input))
		key := clientRateLimitKey(r) + ":tokens"
		if tokenRPM <= 0 || tokenBurst <= 0 {
			estTokens = 0
		}
		if estTokens > 0 && !h.limiter.AllowWithLimits(key, estTokens, tokenRPM, tokenBurst) {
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

	estimatedTokens := ratelimit.EstimateTokens(embeddingInputChars(req.Input))
	var budgetReservation *budget.Reservation
	if h.budgetMgr != nil {
		var err error
		providerName := ""
		if primary, resolveErr := h.registry.Resolve(req.Model); resolveErr == nil {
			providerName = primary.Name()
		}
		estimate, estimateErr := h.budgetMgr.CostForEmbedding(providerName, req.Model, estimatedTokens)
		if estimateErr != nil {
			writeBudgetError(w, estimateErr)
			return
		}
		budgetReservation, err = h.budgetMgr.Reserve(tenantID, estimatedTokens, estimate.USD)
		if err != nil {
			writeBudgetError(w, err)
			return
		}
	}
	budgetCommitted := false
	defer func() {
		if budgetReservation != nil && !budgetCommitted {
			budgetReservation.Cancel()
		}
	}()

	requestID := r.Header.Get("X-Request-ID")
	ctx := r.Context()

	tracer := otel.Tracer("gateway.embeddings")
	ctx, span := tracer.Start(ctx, "embeddings")
	span.SetAttributes(attribute.String("model", req.Model), attribute.String("request_id", requestID))
	defer span.End()

	resp, provName, err := h.dispatch(ctx, req, requestID)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		span.RecordError(err)
		if !errors.Is(err, provider.ErrNoProvider) {
			h.log.Error("embeddings dispatch failed", "model", req.Model, "request_id", requestID, "error", err)
		}
		writeDispatchError(w, err)
		return
	}
	span.SetAttributes(attribute.String("provider", provName))

	// Usage is prompt tokens by definition for embeddings; TotalTokens mirrors
	// it in every provider implementation, but prefer the explicit field.
	actualTokens := resp.Usage.PromptTokens
	if actualTokens == 0 {
		actualTokens = resp.Usage.TotalTokens
	}
	// Metrics are independent of budget configuration: a deployment without a
	// budget manager still needs token accounting.
	metrics.ObserveTokens(provName, actualTokens, 0)
	metrics.CircuitState.WithLabelValues(provName).Set(float64(h.breakerFor(provName).StateReadOnly()))

	costUSD := 0.0
	if h.budgetMgr != nil {
		estimate, estimateErr := h.budgetMgr.CostForEmbedding(provName, req.Model, actualTokens)
		if estimateErr != nil {
			h.log.Warn("embedding price unavailable after dispatch; using fallback estimate", "provider", provName, "model", req.Model, "error", estimateErr)
			estimate.USD = h.budgetMgr.CostForTokens(actualTokens)
		}
		costUSD = estimate.USD
		metrics.ObserveCost(provName, req.Model, estimate.USD, estimate.Known)
		if budgetReservation != nil {
			if err := budgetReservation.CommitWithRetry(actualTokens, estimate.USD, 3); err != nil {
				h.log.Warn("embedding budget adjustment exceeded estimate", "tenant", tenantID, "error", err)
			}
			budgetCommitted = true
		}
	}
	if writer := h.ledgerWriter(); writer != nil {
		event := newUsageEvent(r, startedAt)
		event.Provider = provName
		event.Model = req.Model
		event.PromptTokens = actualTokens
		event.TotalTokens = actualTokens
		event.CostUSD = costUSD
		writer.Record(event)
	}
	h.log.Info("embeddings", "model", req.Model, "provider", provName, "request_id", requestID, "input_count", len(resp.Data))

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Gateway-Provider", provName)
	if useCache && cacheKey != "" {
		data, marshalErr := json.Marshal(resp)
		if marshalErr == nil {
			cached.Set(cacheKey, data, cacheTTL)
			w.Header().Set("X-Cache", "MISS")
			metrics.CacheSize.Set(float64(cached.Stats().Size))
			_, _ = w.Write(data)
			return
		}
	}
	_ = json.NewEncoder(w).Encode(resp)
}

// resolveCacheTTL mirrors Handler.resolveCacheTTL for embeddings.
func (h *EmbeddingsHandler) resolveCacheTTL(r *http.Request, configured, max time.Duration) time.Duration {
	ttl := configured
	if ttlHeader := r.Header.Get("X-Cache-TTL"); ttlHeader != "" {
		if d, parseErr := time.ParseDuration(ttlHeader); parseErr == nil && d > 0 {
			ttl = d
		}
	}
	if ttl <= 0 {
		ttl = defaultCacheTTL
	}
	return cache.ClampTTL(ttl, max)
}

// supportsEncodingFormat reports whether the resolved provider can honour the
// requested wire encoding. base64 is an OpenAI-compatible passthrough; Gemini
// and Anthropic return float vectors, so promising base64 there would be a
// silent contract break. Returning 400 lets the client choose float instead.
func (h *EmbeddingsHandler) supportsEncodingFormat(req provider.EmbeddingRequest) bool {
	switch req.EncodingFormat {
	case "", "float":
		return true
	case "base64":
		primary, err := h.registry.Resolve(req.Model)
		if err != nil {
			// Unknown model: let dispatch return 404 rather than masking it
			// with an unsupported_parameter error.
			return true
		}
		return canHonorEncodingFormat(primary, req.EncodingFormat)
	default:
		return false
	}
}

// canHonorEncodingFormat reports whether p can return the requested wire
// encoding. It is applied to the primary and to every fallback: a provider
// that only returns float vectors must never receive a base64 request.
func canHonorEncodingFormat(p provider.Provider, format string) bool {
	switch format {
	case "", "float":
		return true
	case "base64":
		return isOpenAIPassthrough(p)
	default:
		return false
	}
}

// isOpenAIPassthrough reports whether provider forwards the OpenAI embeddings
// body verbatim and therefore understands encoding_format. Kept as a type
// assertion so providers can opt in without a proxy change.
func isOpenAIPassthrough(p provider.Provider) bool {
	if _, ok := p.(*provider.OpenAI); ok {
		return true
	}
	type encodingFormatProvider interface {
		SupportsEncodingFormat(string) bool
	}
	if ep, ok := p.(encodingFormatProvider); ok {
		return ep.SupportsEncodingFormat("base64")
	}
	return false
}

func embeddingInputChars(input any) int {
	switch v := input.(type) {
	case string:
		return len(v)
	case []string:
		chars := 0
		for _, s := range v {
			chars += len(s)
		}
		return chars
	case []any:
		chars := 0
		for _, item := range v {
			if s, ok := item.(string); ok {
				chars += len(s)
			}
		}
		return chars
	default:
		return 0
	}
}

func (h *EmbeddingsHandler) dispatch(ctx context.Context, req provider.EmbeddingRequest, requestID string) (provider.EmbeddingResponse, string, error) {
	var lastErr error
	// try primary
	primary, err := h.registry.Resolve(req.Model)
	if err != nil {
		return provider.EmbeddingResponse{}, "", err
	}
	attempted := map[string]bool{primary.Name(): true}
	if embedder, ok := primary.(provider.Embedder); ok {
		if !h.breakerFor(primary.Name()).Allow() {
			h.log.Warn("embeddings circuit open, skipping primary", "provider", primary.Name(), "request_id", requestID)
		} else {
			resp, err := h.embedWithRetry(ctx, embedder, req)
			if err == nil {
				h.breakerFor(primary.Name()).RecordSuccess()
				return resp, primary.Name(), nil
			}
			settleBreakerFailure(h.breakerFor(primary.Name()), err)
			lastErr = err
			if !provider.IsRetryable(err) {
				return provider.EmbeddingResponse{}, "", err
			}
			h.log.Warn("embeddings primary failed, attempting fallback", "provider", primary.Name(), "model", req.Model, "request_id", requestID, "error", err)
		}
	} else {
		// provider doesn't support embeddings, treat as retryable to try fallback
		lastErr = fmt.Errorf("provider %s does not support embeddings", primary.Name())
		h.log.Warn("provider does not support embeddings, trying fallback", "provider", primary.Name(), "request_id", requestID)
	}

	fallbackChain := h.getFallbackChain()
	for _, name := range fallbackChain {
		if attempted[name] {
			continue
		}
		if name == primary.Name() {
			continue
		}
		fb, ok := h.registry.Get(name)
		if !ok {
			continue
		}
		attempted[name] = true
		embedder, ok := fb.(provider.Embedder)
		if !ok {
			continue
		}
		// Never send base64 to a provider that only emits float vectors; the
		// silent contract break is worse than another retryable failure.
		if !canHonorEncodingFormat(fb, req.EncodingFormat) {
			metrics.CapabilityMismatches.WithLabelValues(fb.Name(), "encoding_format", "fallback_skipped").Inc()
			h.log.Warn("embeddings fallback skipped: cannot honor encoding_format",
				"provider", fb.Name(),
				"encoding_format", req.EncodingFormat,
				"request_id", requestID,
			)
			continue
		}
		// Forwarding the primary's model name to another vendor is what turned
		// an OpenAI outage into a 404 from Gemini/Anthropic. Pick a model the
		// fallback owns (or aliases) and that the capability table marks as an
		// embedding model; skip capable-less fallbacks instead.
		mappedModel, capable := h.registry.RemapForFallbackEmbedding(req.Model, fb)
		if !capable {
			metrics.CapabilityMismatches.WithLabelValues(fb.Name(), "embeddings", "fallback_skipped").Inc()
			h.log.Warn("embeddings fallback skipped: no embedding model",
				"provider", fb.Name(),
				"model", req.Model,
				"request_id", requestID,
			)
			continue
		}
		mappedReq := req
		mappedReq.Model = mappedModel
		breaker := h.breakerFor(fb.Name())
		if !breaker.Allow() {
			continue
		}
		resp, err := h.embedWithRetry(ctx, embedder, mappedReq)
		if err == nil {
			breaker.RecordSuccess()
			h.log.Info("embeddings fallback succeeded", "provider", fb.Name(), "model", mappedReq.Model, "request_id", requestID)
			return resp, fb.Name(), nil
		}
		settleBreakerFailure(breaker, err)
		h.log.Warn("embeddings fallback failed", "provider", fb.Name(), "model", mappedReq.Model, "request_id", requestID, "error", err)
		// Keep the primary retryable error: a non-retryable fallback error
		// (usually a 404 for a model the fallback does not own) describes the
		// fallback choice, not the caller's request. Masking the primary
		// outage with it would blame the client for a valid model.
		if provider.IsRetryable(err) {
			lastErr = err
		}
	}
	if lastErr != nil {
		return provider.EmbeddingResponse{}, "", lastErr
	}
	return provider.EmbeddingResponse{}, "", errors.New("all providers failed for embeddings model " + req.Model)
}

func (h *EmbeddingsHandler) embedWithRetry(ctx context.Context, embedder provider.Embedder, req provider.EmbeddingRequest) (provider.EmbeddingResponse, error) {
	var response provider.EmbeddingResponse
	err := resilience.Do(ctx, h.getRetryConfig(), provider.IsRetryable, func() error {
		var err error
		response, err = embedder.Embed(ctx, req)
		return err
	})
	return response, err
}
