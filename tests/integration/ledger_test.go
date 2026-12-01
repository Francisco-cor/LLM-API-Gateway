//go:build integration

package integration

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/Francisco-cor/LLM-API-Gateway/internal/ledger"
	"github.com/jackc/pgx/v5/pgxpool"
)

// postgresURL returns LEDGER_POSTGRES_URL (or POSTGRES_URL). Without one the
// test skips; with REQUIRE_POSTGRES=1 or INTEGRATION_STRICT=1 an absent or
// unreachable database fails the suite. Example:
//
//	LEDGER_POSTGRES_URL=postgres://gateway:gateway@127.0.0.1:55432/gateway?sslmode=disable \
//	  REQUIRE_POSTGRES=1 go test -tags=integration ./tests/integration -run Ledger -v
func postgresURL(t *testing.T) string {
	t.Helper()
	url := os.Getenv("LEDGER_POSTGRES_URL")
	if url == "" {
		url = os.Getenv("POSTGRES_URL")
	}
	strict := os.Getenv("REQUIRE_POSTGRES") == "1" || os.Getenv("INTEGRATION_STRICT") == "1"
	if url == "" {
		if strict {
			t.Fatal("REQUIRE_POSTGRES/INTEGRATION_STRICT is set but LEDGER_POSTGRES_URL is empty")
		}
		t.Skip("set LEDGER_POSTGRES_URL to run the usage ledger integration test")
	}
	return url
}

func TestLedgerPostgresMigrateWriteAndDedupe(t *testing.T) {
	url := postgresURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	sink, err := ledger.OpenPostgres(ctx, url)
	if err != nil {
		t.Fatalf("OpenPostgres: %v", err)
	}
	defer sink.Close()

	// Running twice must be a no-op: CI restarts the same database.
	if err := sink.Migrate(ctx); err != nil {
		t.Fatalf("first Migrate: %v", err)
	}
	if err := sink.Migrate(ctx); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}

	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatalf("query pool: %v", err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, "truncate usage_events restart identity"); err != nil {
		t.Fatalf("truncate: %v", err)
	}

	// 0003 removes the global (tenant, idempotency_key) unique index; only the
	// event_id index remains for ingest idempotency.
	var indexCount int
	if err := pool.QueryRow(ctx,
		"select count(*) from pg_indexes where schemaname = current_schema() and indexname = 'usage_events_idempotency_idx'",
	).Scan(&indexCount); err != nil {
		t.Fatalf("index lookup: %v", err)
	}
	if indexCount != 0 {
		t.Fatal("usage_events_idempotency_idx still exists; migration 0003 did not apply")
	}

	base := ledger.Event{
		RequestID:        "req-1",
		IdempotencyKey:   "idem-1",
		Tenant:           "tenant-a",
		Provider:         "openai",
		Model:            "gpt-4o",
		PromptTokens:     10,
		CompletionTokens: 5,
		TotalTokens:      15,
		CostUSD:          0.000123,
		StatusCode:       200,
		Latency:          42 * time.Millisecond,
		CreatedAt:        time.Now().UTC(),
	}
	first := base
	first.EventID = ledger.NewEventID()
	second := base
	second.EventID = ledger.NewEventID()
	second.RequestID = "req-2"
	second.IdempotencyKey = "idem-2"
	// Same event_id as the first: a retry after a network error.
	retry := first
	// Same Idempotency-Key but a new event id: a separate, billable request.
	replay := base
	replay.EventID = ledger.NewEventID()
	replay.RequestID = "req-3"

	if err := sink.WriteEvents(ctx, []ledger.Event{first, second, retry, replay}); err != nil {
		t.Fatalf("WriteEvents: %v", err)
	}

	var rows, retried int
	if err := pool.QueryRow(ctx, "select count(*) from usage_events").Scan(&rows); err != nil {
		t.Fatalf("count: %v", err)
	}
	if rows != 3 {
		t.Fatalf("rows = %d, want 3 (retry absorbed, replay kept)", rows)
	}
	if err := pool.QueryRow(ctx, "select count(*) from usage_events where event_id = $1", first.EventID).Scan(&retried); err != nil {
		t.Fatalf("retry count: %v", err)
	}
	if retried != 1 {
		t.Fatalf("rows for event_id = %d, want 1", retried)
	}

	var requestID, provider string
	var prompt, completion int
	var cost float64
	if err := pool.QueryRow(ctx,
		"select request_id, provider, prompt_tokens, completion_tokens, cost_usd::float8 from usage_events where event_id = $1",
		first.EventID,
	).Scan(&requestID, &provider, &prompt, &completion, &cost); err != nil {
		t.Fatalf("select first: %v", err)
	}
	if requestID != "req-1" || provider != "openai" || prompt != 10 || completion != 5 {
		t.Fatalf("row = request_id=%q provider=%q prompt=%d completion=%d", requestID, provider, prompt, completion)
	}
	if cost != 0.000123 {
		t.Fatalf("cost = %v, want 0.000123", cost)
	}

	if err := pool.QueryRow(ctx,
		"select request_id from usage_events where event_id = $1", replay.EventID,
	).Scan(&requestID); err != nil {
		t.Fatalf("select replay: %v", err)
	}
	if requestID != "req-3" {
		t.Fatalf("replay request_id = %q, want req-3", requestID)
	}

	var latency int
	if err := pool.QueryRow(ctx, "select latency_ms from usage_events where event_id = $1", first.EventID).Scan(&latency); err != nil {
		t.Fatalf("latency: %v", err)
	}
	if latency != 42 {
		t.Fatalf("latency_ms = %d, want 42", latency)
	}

	usage, err := sink.UsageByTenant(ctx, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	if err != nil {
		t.Fatalf("UsageByTenant: %v", err)
	}
	tenantUsage, ok := usage["tenant-a"]
	if !ok {
		t.Fatalf("tenant-a missing from usage: %+v", usage)
	}
	if tenantUsage.Events != 3 || tenantUsage.PromptTokens != 30 || tenantUsage.CompletionTokens != 15 || tenantUsage.TotalTokens != 45 {
		t.Fatalf("tenant usage = %+v", tenantUsage)
	}
	if tenantUsage.CostUSD != 0.000369 {
		t.Fatalf("tenant cost = %v, want 0.000369", tenantUsage.CostUSD)
	}
	outside, err := sink.UsageByTenant(ctx, time.Now().Add(-2*time.Hour), time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatalf("UsageByTenant outside: %v", err)
	}
	if len(outside) != 0 {
		t.Fatalf("usage outside window = %+v", outside)
	}
}

func TestLedgerPostgresKeepsSameIdempotencyKeyAcrossEndpoints(t *testing.T) {
	url := postgresURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	sink, err := ledger.OpenPostgres(ctx, url)
	if err != nil {
		t.Fatalf("OpenPostgres: %v", err)
	}
	defer sink.Close()
	if err := sink.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatalf("query pool: %v", err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, "truncate usage_events restart identity"); err != nil {
		t.Fatalf("truncate: %v", err)
	}

	base := ledger.Event{
		IdempotencyKey: "idem-shared",
		Tenant:         "tenant-b",
		Provider:       "openai",
		StatusCode:     200,
		CreatedAt:      time.Now().UTC(),
	}
	chat := base
	chat.EventID = ledger.NewEventID()
	chat.RequestID = "req-chat"
	chat.Model = "gpt-4o"
	chat.PromptTokens = 10
	chat.CompletionTokens = 5
	chat.TotalTokens = 15
	chat.CostUSD = 0.000123
	embeddings := base
	embeddings.EventID = ledger.NewEventID()
	embeddings.RequestID = "req-embeddings"
	embeddings.Model = "text-embedding-3-small"
	embeddings.PromptTokens = 4
	embeddings.TotalTokens = 4
	embeddings.CostUSD = 0.0000004

	if err := sink.WriteEvents(ctx, []ledger.Event{chat, embeddings}); err != nil {
		t.Fatalf("WriteEvents: %v", err)
	}

	var rows int
	if err := pool.QueryRow(ctx,
		"select count(*) from usage_events where tenant = $1 and idempotency_key = $2",
		"tenant-b", "idem-shared",
	).Scan(&rows); err != nil {
		t.Fatalf("count: %v", err)
	}
	if rows != 2 {
		t.Fatalf("rows for the shared Idempotency-Key = %d, want 2 (chat and embeddings)", rows)
	}

	usage, err := sink.UsageByTenant(ctx, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	if err != nil {
		t.Fatalf("UsageByTenant: %v", err)
	}
	tenantUsage, ok := usage["tenant-b"]
	if !ok {
		t.Fatalf("tenant-b missing from usage: %+v", usage)
	}
	if tenantUsage.Events != 2 || tenantUsage.PromptTokens != 14 || tenantUsage.CompletionTokens != 5 || tenantUsage.TotalTokens != 19 {
		t.Fatalf("tenant usage = %+v", tenantUsage)
	}
	if tenantUsage.CostUSD != 0.0001234 {
		t.Fatalf("tenant cost = %v, want 0.0001234", tenantUsage.CostUSD)
	}
}
