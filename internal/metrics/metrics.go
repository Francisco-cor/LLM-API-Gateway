package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	RequestsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "gateway_requests_total",
		Help: "Total HTTP requests handled by the gateway",
	}, []string{"method", "path", "status", "provider"})

	RequestDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name: "gateway_request_duration_seconds",
		Help: "Histogram of request latency",
		// Non-streaming completions routinely exceed the 10s Prometheus
		// default ceiling; buckets up to 300s keep p95/p99 meaningful instead
		// of collapsing into +Inf.
		Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300},
	}, []string{"method", "path", "provider"})

	TokensTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "gateway_tokens_total",
		Help: "Total tokens processed (prompt + completion)",
	}, []string{"provider", "type"}) // type=prompt|completion|total

	CostsUSDTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "gateway_cost_usd_total",
		Help: "Estimated provider cost in USD, split by pricing provenance (model is the configured model or matching pattern)",
	}, []string{"provider", "model", "pricing"}) // pricing=known|fallback

	ProviderErrors = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "gateway_provider_errors_total",
		Help: "Provider errors by provider and code",
	}, []string{"provider", "code"})

	CircuitState = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "gateway_circuit_state",
		Help: "Circuit breaker state (0=closed,1=open,2=half-open)",
	}, []string{"provider"})

	CacheHits = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "gateway_cache_hits_total",
		Help: "Cache hits vs misses",
	}, []string{"result"}) // result=hit|miss

	// CapabilityMismatches counts requests rejected before any provider call
	// and fallbacks skipped because a model cannot serve tools/vision/JSON.
	CapabilityMismatches = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "gateway_capability_mismatches_total",
		Help: "Capability mismatches by provider, missing capability and action",
	}, []string{"provider", "capability", "action"}) // action=request_rejected|fallback_skipped

	// IdempotencyRequests counts Idempotency-Key outcomes.
	IdempotencyRequests = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "gateway_idempotency_requests_total",
		Help: "Idempotency-Key outcomes",
	}, []string{"result"}) // result=miss|replay|conflict|in_progress|invalid|bypass

	CacheSize = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "gateway_cache_size",
		Help: "Current cache size (entries)",
	})

	// StreamTTFT measures time from accepting the request to the first byte of
	// the first SSE chunk. Streaming latency is dominated by this number, which
	// request_duration conflates with the whole completion.
	StreamTTFT = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "gateway_stream_ttft_seconds",
		Help:    "Time to first streamed token (first SSE chunk)",
		Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10, 30},
	}, []string{"provider"})

	// StreamDuration measures how long the SSE response stayed open. A stream
	// cut short by an upstream failure is recorded too, so the histogram is
	// also a coarse view of incomplete generations.
	StreamDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "gateway_stream_duration_seconds",
		Help:    "Duration of streamed responses",
		Buckets: []float64{0.1, 0.5, 1, 2, 5, 10, 30, 60, 120, 300},
	}, []string{"provider"})

	// LedgerEvents follows the append-only usage ledger: queued, written,
	// dropped (queue full), rejected (writer closed), failed (sink gave up) and
	// deadletter (a per-event error log with enough data to replay the row).
	LedgerEvents = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "gateway_ledger_events_total",
		Help: "Usage ledger events by outcome",
	}, []string{"result"})

	LedgerQueueDepth = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "gateway_ledger_queue_depth",
		Help: "Usage ledger events waiting in the bounded queue",
	})

	LedgerWriteErrors = promauto.NewCounter(prometheus.CounterOpts{
		Name: "gateway_ledger_write_errors_total",
		Help: "Failed usage ledger batch writes (including retries)",
	})

	LedgerWriteDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "gateway_ledger_write_seconds",
		Help:    "Latency of one usage ledger batch write attempt",
		Buckets: []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5},
	})

	LedgerBatchSize = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "gateway_ledger_batch_size",
		Help:    "Events per successfully written usage ledger batch",
		Buckets: []float64{1, 5, 10, 25, 50, 100, 200, 500, 1000},
	})

	// Ledger reconciliation compares committed ledger usage with budget
	// counters. `result` is ok, drift or error.
	LedgerReconcileRuns = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "gateway_ledger_reconciliation_runs_total",
		Help: "Ledger reconciliation runs by result",
	}, []string{"result"})

	LedgerReconcileDriftUSD = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "gateway_ledger_reconciliation_drift_usd",
		Help: "Absolute USD difference between ledger and budget for the current month",
	}, []string{"tenant"})

	LedgerReconcileDriftTokens = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "gateway_ledger_reconciliation_drift_tokens",
		Help: "Absolute token difference between ledger and budget for the current month",
	}, []string{"tenant"})

	LedgerReconcileDriftRatio = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "gateway_ledger_reconciliation_drift_ratio",
		Help: "Relative USD drift between ledger and budget (0.005 = 0.5%)",
	}, []string{"tenant"})

	// Control plane state, sampled by the credential poll loop.
	ControlPlaneCredentials = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "gateway_control_plane_credentials",
		Help: "Active API keys loaded from the Postgres control plane",
	})

	ControlPlaneRevision = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "gateway_control_plane_revision",
		Help: "Last control_plane_state.revision observed by this replica",
	})
)

func ObserveTokens(provider string, prompt, completion int) {
	TokensTotal.WithLabelValues(provider, "prompt").Add(float64(prompt))
	TokensTotal.WithLabelValues(provider, "completion").Add(float64(completion))
	TokensTotal.WithLabelValues(provider, "total").Add(float64(prompt + completion))
}

func ObserveCost(provider, model string, usd float64, known bool) {
	if usd <= 0 {
		return
	}
	pricingSource := "fallback"
	if known {
		pricingSource = "known"
	}
	CostsUSDTotal.WithLabelValues(provider, model, pricingSource).Add(usd)
}
