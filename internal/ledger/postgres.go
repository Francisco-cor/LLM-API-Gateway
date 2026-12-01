package ledger

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Francisco-cor/LLM-API-Gateway/internal/migrate"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PostgresSink batches inserts into usage_events. It is safe for concurrent
// use; the writer serializes batches, but Ping may race with a write.
type PostgresSink struct {
	pool *pgxpool.Pool
}

// OpenPostgres connects and verifies reachability. The URL is never echoed in
// an error because it routinely embeds a password.
func OpenPostgres(ctx context.Context, url string) (*PostgresSink, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, errors.New("ledger.postgres_url is invalid (check scheme, host and percent-encoding)")
	}
	// The ledger is a low-volume async writer; a few connections are enough
	// and keep it from competing with the control plane for a pool.
	cfg.MaxConns = 4
	cfg.MinConns = 0
	cfg.MaxConnIdleTime = 5 * time.Minute
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("open ledger postgres pool: %w", err)
	}
	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping ledger postgres: %w", sanitizePQError(err))
	}
	return &PostgresSink{pool: pool}, nil
}

// NewPostgresSink wraps an existing pool (tests and embedders).
func NewPostgresSink(pool *pgxpool.Pool) *PostgresSink {
	return &PostgresSink{pool: pool}
}

const insertUsageEventSQL = `
insert into usage_events (
    event_id, request_id, idempotency_key, tenant, api_key_id, provider, model,
    prompt_tokens, completion_tokens, total_tokens, cost_usd, status_code,
    latency_ms, stream, cache_hit, created_at
) values (
    $1::uuid, $2, nullif($3, ''), $4, $5, $6, $7,
    $8, $9, $10, $11::numeric, $12,
    $13, $14, $15, $16
)
on conflict (event_id) do nothing`

// WriteEvents inserts a batch atomically. ON CONFLICT (event_id) DO NOTHING
// makes a retry after a partial network failure idempotent. Events that reuse
// an Idempotency-Key are distinct requests and are kept: there is no
// request-level dedupe in the schema.
func (s *PostgresSink) WriteEvents(ctx context.Context, events []Event) error {
	if len(events) == 0 {
		return nil
	}
	if s == nil || s.pool == nil {
		return errors.New("ledger postgres sink is not configured")
	}
	batch := &pgx.Batch{}
	for _, event := range events {
		latencyMS := event.Latency.Milliseconds()
		batch.Queue(insertUsageEventSQL,
			event.EventID,
			event.RequestID,
			event.IdempotencyKey,
			event.Tenant,
			event.APIKeyID,
			event.Provider,
			event.Model,
			event.PromptTokens,
			event.CompletionTokens,
			event.TotalTokens,
			formatUSD(event.CostUSD),
			event.StatusCode,
			latencyMS,
			event.Stream,
			event.CacheHit,
			event.CreatedAt.UTC(),
		)
	}
	results := s.pool.SendBatch(ctx, batch)
	defer func() { _ = results.Close() }()
	for range events {
		if _, err := results.Exec(); err != nil {
			return fmt.Errorf("insert usage event: %w", sanitizePQError(err))
		}
	}
	return nil
}

// Ping checks the pool for readiness integrations.
func (s *PostgresSink) Ping(ctx context.Context) error {
	if s == nil || s.pool == nil {
		return errors.New("ledger postgres sink is not configured")
	}
	return s.pool.Ping(ctx)
}

// Migrate applies the embedded schema to this sink's database.
func (s *PostgresSink) Migrate(ctx context.Context) error {
	if s == nil {
		return errors.New("ledger postgres sink is not configured")
	}
	return Migrate(ctx, s.pool)
}

// Close releases the pool.
func (s *PostgresSink) Close() {
	if s != nil && s.pool != nil {
		s.pool.Close()
	}
}

func formatUSD(value float64) string {
	if value < 0 {
		value = 0
	}
	return fmt.Sprintf("%.8f", value)
}

// sanitizePQError strips connection strings that pgx may embed in errors.
func sanitizePQError(err error) error {
	if err == nil {
		return nil
	}
	message := err.Error()
	if strings.Contains(message, "postgres://") || strings.Contains(message, "postgresql://") {
		return errors.New("postgres operation failed (connection details redacted)")
	}
	return err
}

// Migrate applies the embedded schema to this sink's database. It is kept as
// a package function for callers that only hold a pool.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	return migrate.Run(ctx, pool)
}

// TenantUsage aggregates ledger rows for one tenant over a time window.
type TenantUsage struct {
	Tenant           string
	Events           int
	PromptTokens     int
	CompletionTokens int
	TotalTokens      int
	CostUSD          float64
}

// UsageByTenant aggregates committed usage for reconciliation. The window is
// [from, to); callers normally pass the start of the UTC month and now.
func (s *PostgresSink) UsageByTenant(ctx context.Context, from, to time.Time) (map[string]TenantUsage, error) {
	if s == nil || s.pool == nil {
		return nil, errors.New("ledger postgres sink is not configured")
	}
	rows, err := s.pool.Query(ctx, `
		select tenant,
		       count(*),
		       coalesce(sum(prompt_tokens), 0),
		       coalesce(sum(completion_tokens), 0),
		       coalesce(sum(total_tokens), 0),
		       coalesce(sum(cost_usd), 0)::float8
		from usage_events
		where created_at >= $1 and created_at < $2
		group by tenant`, from.UTC(), to.UTC())
	if err != nil {
		return nil, sanitizePQError(err)
	}
	defer rows.Close()
	out := make(map[string]TenantUsage)
	for rows.Next() {
		var usage TenantUsage
		var events, prompt, completion, total int64
		if err := rows.Scan(&usage.Tenant, &events, &prompt, &completion, &total, &usage.CostUSD); err != nil {
			return nil, sanitizePQError(err)
		}
		usage.Events = int(events)
		usage.PromptTokens = int(prompt)
		usage.CompletionTokens = int(completion)
		usage.TotalTokens = int(total)
		out[usage.Tenant] = usage
	}
	return out, sanitizePQError(rows.Err())
}
