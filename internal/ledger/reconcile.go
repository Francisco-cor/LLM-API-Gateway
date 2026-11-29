package ledger

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"time"

	"github.com/Francisco-cor/LLM-API-Gateway/internal/metrics"
)

// BudgetUsage is the committed budget counter for one tenant and month.
type BudgetUsage struct {
	Tokens int
	USD    float64
}

// UsageQuerier is the ledger side of reconciliation (implemented by
// *PostgresSink; faked in tests).
type UsageQuerier interface {
	UsageByTenant(ctx context.Context, from, to time.Time) (map[string]TenantUsage, error)
}

// Reconciler compares the append-only ledger with the budget counters. Budget
// counters are authoritative for admission; the ledger is the audit trail. A
// sustained drift means events are being lost, priced differently, or committed
// to the wrong month.
type Reconciler struct {
	ledger    UsageQuerier
	budget    func(context.Context, string) (BudgetUsage, error)
	threshold float64
	log       *slog.Logger
}

// NewReconciler wires the ledger query and the budget snapshot. threshold is a
// relative USD drift (0.005 = 0.5%).
func NewReconciler(ledger UsageQuerier, budget func(context.Context, string) (BudgetUsage, error), threshold float64, log *slog.Logger) *Reconciler {
	if log == nil {
		log = slog.Default()
	}
	return &Reconciler{ledger: ledger, budget: budget, threshold: threshold, log: log}
}

// Run reconciles the [from, to) window. Per-tenant budget errors do not stop
// the other tenants; they are returned joined so the caller can log them.
func (r *Reconciler) Run(ctx context.Context, from, to time.Time) error {
	if r == nil || r.ledger == nil || r.budget == nil {
		return nil
	}
	usage, err := r.ledger.UsageByTenant(ctx, from, to)
	if err != nil {
		metrics.LedgerReconcileRuns.WithLabelValues("error").Inc()
		return fmt.Errorf("ledger reconciliation query: %w", err)
	}
	tenants := make([]string, 0, len(usage))
	for tenant := range usage {
		tenants = append(tenants, tenant)
	}
	sort.Strings(tenants)

	var errs []error
	for _, tenant := range tenants {
		ledgerUsage := usage[tenant]
		budgetUsage, err := r.budget(ctx, tenant)
		if err != nil {
			metrics.LedgerReconcileRuns.WithLabelValues("error").Inc()
			errs = append(errs, fmt.Errorf("tenant %q budget snapshot: %w", tenant, err))
			continue
		}
		driftUSD := math.Abs(ledgerUsage.CostUSD - budgetUsage.USD)
		driftTokens := math.Abs(float64(ledgerUsage.TotalTokens - budgetUsage.Tokens))
		base := math.Max(ledgerUsage.CostUSD, budgetUsage.USD)
		ratio := 0.0
		if base > 0 {
			ratio = driftUSD / base
		}
		metrics.LedgerReconcileDriftUSD.WithLabelValues(tenant).Set(driftUSD)
		metrics.LedgerReconcileDriftTokens.WithLabelValues(tenant).Set(driftTokens)
		metrics.LedgerReconcileDriftRatio.WithLabelValues(tenant).Set(ratio)
		if ratio > r.threshold {
			metrics.LedgerReconcileRuns.WithLabelValues("drift").Inc()
			r.log.Warn("usage ledger and budget drifted",
				"tenant", tenant,
				"drift_usd", driftUSD,
				"drift_ratio", fmt.Sprintf("%.4f", ratio),
				"ledger_usd", ledgerUsage.CostUSD,
				"budget_usd", budgetUsage.USD,
				"ledger_tokens", ledgerUsage.TotalTokens,
				"budget_tokens", budgetUsage.Tokens,
				"threshold", r.threshold,
			)
			continue
		}
		metrics.LedgerReconcileRuns.WithLabelValues("ok").Inc()
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
}
