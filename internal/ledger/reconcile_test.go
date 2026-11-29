package ledger

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"
)

type fakeUsageQuerier struct {
	usage map[string]TenantUsage
	err   error
}

func (f *fakeUsageQuerier) UsageByTenant(context.Context, time.Time, time.Time) (map[string]TenantUsage, error) {
	return f.usage, f.err
}

func TestReconcilerReportsDrift(t *testing.T) {
	var logs bytes.Buffer
	reconciler := NewReconciler(
		&fakeUsageQuerier{usage: map[string]TenantUsage{
			"acme": {Tenant: "acme", Events: 2, TotalTokens: 100, CostUSD: 1.0},
			"beta": {Tenant: "beta", Events: 1, TotalTokens: 50, CostUSD: 0.5},
		}},
		func(_ context.Context, tenant string) (BudgetUsage, error) {
			switch tenant {
			case "acme":
				return BudgetUsage{Tokens: 100, USD: 1.0}, nil
			case "beta":
				return BudgetUsage{Tokens: 40, USD: 0.4}, nil
			default:
				return BudgetUsage{}, errors.New("unexpected tenant")
			}
		},
		0.01,
		slog.New(slog.NewTextHandler(&logs, nil)),
	)
	if err := reconciler.Run(context.Background(), time.Now().Add(-time.Hour), time.Now()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	output := logs.String()
	if !strings.Contains(output, "tenant=beta") {
		t.Fatalf("drift log missing beta: %s", output)
	}
	if strings.Contains(output, "tenant=acme") {
		t.Fatalf("exact tenant logged as drift: %s", output)
	}
}

func TestReconcilerJoinsBudgetErrors(t *testing.T) {
	reconciler := NewReconciler(
		&fakeUsageQuerier{usage: map[string]TenantUsage{"acme": {Tenant: "acme", CostUSD: 1}}},
		func(context.Context, string) (BudgetUsage, error) { return BudgetUsage{}, errors.New("redis down") },
		0.01,
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	err := reconciler.Run(context.Background(), time.Now().Add(-time.Hour), time.Now())
	if err == nil || !strings.Contains(err.Error(), "redis down") {
		t.Fatalf("error = %v, want budget failure", err)
	}
}

func TestReconcilerReturnsLedgerQueryError(t *testing.T) {
	reconciler := NewReconciler(
		&fakeUsageQuerier{err: errors.New("postgres down")},
		func(context.Context, string) (BudgetUsage, error) { return BudgetUsage{}, nil },
		0.01,
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	if err := reconciler.Run(context.Background(), time.Now().Add(-time.Hour), time.Now()); err == nil {
		t.Fatal("ledger query error was swallowed")
	}
}
