package ledger

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Francisco-cor/LLM-API-Gateway/migrations"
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
on conflict do nothing`

// WriteEvents inserts a batch atomically. ON CONFLICT DO NOTHING makes a retry
// after a partial network failure idempotent, and also absorbs a second event
// carrying the same (tenant, Idempotency-Key) pair so a replay cannot
// double-bill.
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

// migrationLockKey serializes concurrent migration runners (multiple replicas
// starting at once).
const migrationLockKey int64 = 0x6c65646765725f31

// Migrate applies embedded migrations in version order under an advisory lock.
// A checksum mismatch fails startup instead of silently running a schema that
// no longer matches the binary.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	if pool == nil {
		return errors.New("migrate: nil pool")
	}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("migrate: acquire connection: %w", sanitizePQError(err))
	}
	defer conn.Release()

	if _, err := conn.Exec(ctx, "select pg_advisory_lock($1)", migrationLockKey); err != nil {
		return fmt.Errorf("migrate: acquire advisory lock: %w", sanitizePQError(err))
	}
	defer func() {
		_, _ = conn.Exec(context.Background(), "select pg_advisory_unlock($1)", migrationLockKey)
	}()

	if _, err := conn.Exec(ctx, `
		create table if not exists schema_migrations (
			version    text primary key,
			checksum   text not null,
			applied_at timestamptz not null default now()
		)`); err != nil {
		return fmt.Errorf("migrate: create schema_migrations: %w", sanitizePQError(err))
	}

	entries, err := migrations.Files.ReadDir(".")
	if err != nil {
		return fmt.Errorf("migrate: read embedded migrations: %w", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".sql") {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)
	if len(names) == 0 {
		return errors.New("migrate: no embedded migrations")
	}

	for _, name := range names {
		data, err := migrations.Files.ReadFile(name)
		if err != nil {
			return fmt.Errorf("migrate: read %s: %w", name, err)
		}
		sum := sha256.Sum256(data)
		checksum := hex.EncodeToString(sum[:])

		var applied string
		err = conn.QueryRow(ctx, "select checksum from schema_migrations where version = $1", name).Scan(&applied)
		switch {
		case err == nil:
			if applied != checksum {
				return fmt.Errorf("migrate: %s was modified after it was applied (checksum mismatch)", name)
			}
			continue
		case !errors.Is(err, pgx.ErrNoRows):
			return fmt.Errorf("migrate: read schema version %s: %w", name, sanitizePQError(err))
		}

		tx, err := conn.Begin(ctx)
		if err != nil {
			return fmt.Errorf("migrate: begin %s: %w", name, sanitizePQError(err))
		}
		if _, err := tx.Exec(ctx, string(data), pgx.QueryExecModeSimpleProtocol); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("migrate: apply %s: %w", name, sanitizePQError(err))
		}
		if _, err := tx.Exec(ctx, "insert into schema_migrations (version, checksum) values ($1, $2)", name, checksum); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("migrate: record %s: %w", name, sanitizePQError(err))
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("migrate: commit %s: %w", name, sanitizePQError(err))
		}
	}
	return nil
}
