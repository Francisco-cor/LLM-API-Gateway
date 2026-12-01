package proxy

import (
	"net/http"
	"time"

	"github.com/Francisco-cor/LLM-API-Gateway/internal/ledger"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/tenant"
)

// newUsageEvent fills the request-derived ledger fields. Callers set provider,
// model, tokens and cost before recording it.
func newUsageEvent(r *http.Request, startedAt time.Time) ledger.Event {
	requestID := r.Header.Get("X-Request-ID")
	return ledger.Event{
		EventID:        ledger.NewEventID(),
		RequestID:      requestID,
		IdempotencyKey: r.Header.Get("Idempotency-Key"),
		Tenant:         tenant.OrAnonymous(r.Context()),
		StatusCode:     http.StatusOK,
		Latency:        time.Since(startedAt),
		CreatedAt:      time.Now().UTC(),
	}
}
