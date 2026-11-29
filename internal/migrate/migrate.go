// Package migrate applies the embedded SQL migrations shared by every
// Postgres-backed component. Version files are checksummed and the whole run is
// serialized with a Postgres advisory lock, so replicas can start together.
package migrate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/Francisco-cor/LLM-API-Gateway/migrations"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// lockKey serializes concurrent migration runners.
const lockKey int64 = 0x6c65646765725f31

// Run applies every embedded migration not yet recorded in schema_migrations.
// A checksum mismatch fails startup instead of silently running a schema that
// no longer matches the binary.
func Run(ctx context.Context, pool *pgxpool.Pool) error {
	if pool == nil {
		return errors.New("migrate: nil pool")
	}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("migrate: acquire connection: %w", sanitizeError(err))
	}
	defer conn.Release()

	if _, err := conn.Exec(ctx, "select pg_advisory_lock($1)", lockKey); err != nil {
		return fmt.Errorf("migrate: acquire advisory lock: %w", sanitizeError(err))
	}
	defer func() {
		_, _ = conn.Exec(context.Background(), "select pg_advisory_unlock($1)", lockKey)
	}()

	if _, err := conn.Exec(ctx, `
		create table if not exists schema_migrations (
			version    text primary key,
			checksum   text not null,
			applied_at timestamptz not null default now()
		)`); err != nil {
		return fmt.Errorf("migrate: create schema_migrations: %w", sanitizeError(err))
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
			return fmt.Errorf("migrate: read schema version %s: %w", name, sanitizeError(err))
		}

		tx, err := conn.Begin(ctx)
		if err != nil {
			return fmt.Errorf("migrate: begin %s: %w", name, sanitizeError(err))
		}
		if _, err := tx.Exec(ctx, string(data), pgx.QueryExecModeSimpleProtocol); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("migrate: apply %s: %w", name, sanitizeError(err))
		}
		if _, err := tx.Exec(ctx, "insert into schema_migrations (version, checksum) values ($1, $2)", name, checksum); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("migrate: record %s: %w", name, sanitizeError(err))
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("migrate: commit %s: %w", name, sanitizeError(err))
		}
	}
	return nil
}

// sanitizeError strips connection strings that pgx may embed in errors.
func sanitizeError(err error) error {
	if err == nil {
		return nil
	}
	message := err.Error()
	if strings.Contains(message, "postgres://") || strings.Contains(message, "postgresql://") {
		return errors.New("postgres operation failed (connection details redacted)")
	}
	return err
}
