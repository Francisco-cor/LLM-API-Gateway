// Package controlplane is the Postgres-backed source of truth for tenants,
// API keys and the control-plane audit trail.
//
// The data plane never queries these tables per request. Replicas load a
// credential snapshot into auth.Store and poll control_plane_state.revision;
// every mutation bumps the revision in the same transaction, so a revocation
// propagates without a restart.
package controlplane

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/Francisco-cor/LLM-API-Gateway/internal/auth"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/config"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/migrate"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	// ErrNotFound means the tenant or key does not exist.
	ErrNotFound = errors.New("not found")
	// ErrConflict means a unique field (tenant slug or key hash) already exists.
	ErrConflict = errors.New("conflict")
	// ErrInvalid means the requested value is not acceptable (closed tenant,
	// malformed UUID, invalid status/scope).
	ErrInvalid = errors.New("invalid")
)

// Tenant is one control-plane tenant. Slug is the identity used by the data
// plane (X-Tenant-ID, budget and ledger rows).
type Tenant struct {
	ID        string    `json:"id"`
	Slug      string    `json:"slug"`
	Name      string    `json:"name"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// APIKey is a stored credential. The hash and plaintext are never returned by
// list/get operations; only Prefix is shown.
type APIKey struct {
	ID        string     `json:"id"`
	Tenant    string     `json:"tenant"`
	Name      string     `json:"name"`
	Prefix    string     `json:"prefix"`
	Scopes    []string   `json:"scopes"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
}

// CreatedKey is returned only by create/rotate. Plaintext is the one and only
// time the caller can see the credential.
type CreatedKey struct {
	APIKey
	Plaintext string `json:"key"`
	// PreviousKeyRetiresAt is set by RotateKey with an overlap: the old key
	// keeps authenticating until this instant. Absent for create.
	PreviousKeyRetiresAt *time.Time `json:"previous_key_retires_at,omitempty"`
}

// Service owns the Postgres pool and maps rows to the control-plane models.
type Service struct {
	pool   *pgxpool.Pool
	log    *slog.Logger
	onKeys func(context.Context)
}

// Open connects and verifies reachability. The URL is never echoed.
func Open(ctx context.Context, url string, log *slog.Logger) (*Service, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, errors.New("control_plane.postgres_url is invalid (check scheme, host and percent-encoding)")
	}
	cfg.MaxConns = 4
	cfg.MinConns = 0
	cfg.MaxConnIdleTime = 5 * time.Minute
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("open control plane pool: %w", err)
	}
	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping control plane postgres: %w", sanitizeError(err))
	}
	if log == nil {
		log = slog.Default()
	}
	return &Service{pool: pool, log: log}, nil
}

// Close releases the pool.
func (s *Service) Close() {
	if s != nil && s.pool != nil {
		s.pool.Close()
	}
}

// Ping checks database reachability.
func (s *Service) Ping(ctx context.Context) error {
	if s == nil || s.pool == nil {
		return errors.New("control plane is not configured")
	}
	return s.pool.Ping(ctx)
}

// Migrate applies the embedded schema (shared runner with the ledger).
func (s *Service) Migrate(ctx context.Context) error {
	if s == nil {
		return errors.New("control plane is not configured")
	}
	return migrate.Run(ctx, s.pool)
}

// SetKeysChanged installs a callback invoked after a successful mutation. It
// refreshes the local auth snapshot immediately; other replicas converge
// through the revision poll.
func (s *Service) SetKeysChanged(fn func(context.Context)) {
	s.onKeys = fn
}

func (s *Service) notify(ctx context.Context) {
	if s.onKeys == nil {
		return
	}
	notifyCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	s.onKeys(notifyCtx)
}

func (s *Service) inTx(ctx context.Context, fn func(pgx.Tx) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return sanitizeError(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if err := fn(tx); err != nil {
		return err
	}
	return sanitizeError(tx.Commit(ctx))
}

// ListTenants returns every tenant ordered by slug.
func (s *Service) ListTenants(ctx context.Context) ([]Tenant, error) {
	rows, err := s.pool.Query(ctx, `
		select id, slug, name, status, created_at, updated_at
		from tenants order by slug`)
	if err != nil {
		return nil, sanitizeError(err)
	}
	defer rows.Close()
	tenants := make([]Tenant, 0)
	for rows.Next() {
		var tenant Tenant
		if err := rows.Scan(&tenant.ID, &tenant.Slug, &tenant.Name, &tenant.Status, &tenant.CreatedAt, &tenant.UpdatedAt); err != nil {
			return nil, sanitizeError(err)
		}
		tenants = append(tenants, tenant)
	}
	return tenants, sanitizeError(rows.Err())
}

// GetTenant returns one tenant by slug.
func (s *Service) GetTenant(ctx context.Context, slug string) (Tenant, error) {
	var tenant Tenant
	err := s.pool.QueryRow(ctx, `
		select id, slug, name, status, created_at, updated_at
		from tenants where slug = $1`, slug).
		Scan(&tenant.ID, &tenant.Slug, &tenant.Name, &tenant.Status, &tenant.CreatedAt, &tenant.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Tenant{}, ErrNotFound
	}
	return tenant, sanitizeError(err)
}

// CreateTenant inserts a tenant and records the audit entry.
func (s *Service) CreateTenant(ctx context.Context, actor, slug, name string) (Tenant, error) {
	slug = strings.TrimSpace(slug)
	name = strings.TrimSpace(name)
	if err := ValidateSlug(slug); err != nil {
		return Tenant{}, err
	}
	if name == "" || len(name) > 128 {
		return Tenant{}, fmt.Errorf("%w: name must be 1..128 characters", ErrInvalid)
	}
	var tenant Tenant
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			insert into tenants (slug, name)
			values ($1, $2)
			returning id, slug, name, status, created_at, updated_at`, slug, name).
			Scan(&tenant.ID, &tenant.Slug, &tenant.Name, &tenant.Status, &tenant.CreatedAt, &tenant.UpdatedAt)
		if err != nil {
			return mapError(err)
		}
		if err := touchRevision(ctx, tx); err != nil {
			return err
		}
		return audit(ctx, tx, actor, "tenant.create", "tenant", slug, nil, tenant)
	})
	if err != nil {
		return Tenant{}, err
	}
	s.notify(ctx)
	return tenant, nil
}

// UpdateTenant applies a partial update and returns the new state. Nil fields
// are left unchanged.
func (s *Service) UpdateTenant(ctx context.Context, actor, slug string, name, status *string) (Tenant, error) {
	if name == nil && status == nil {
		return Tenant{}, fmt.Errorf("%w: nothing to update", ErrInvalid)
	}
	if name != nil {
		trimmed := strings.TrimSpace(*name)
		if trimmed == "" || len(trimmed) > 128 {
			return Tenant{}, fmt.Errorf("%w: name must be 1..128 characters", ErrInvalid)
		}
		name = &trimmed
	}
	if status != nil {
		if err := ValidateStatus(*status); err != nil {
			return Tenant{}, err
		}
	}
	var before, after Tenant
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			select id, slug, name, status, created_at, updated_at
			from tenants where slug = $1 for update`, slug).
			Scan(&before.ID, &before.Slug, &before.Name, &before.Status, &before.CreatedAt, &before.UpdatedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return sanitizeError(err)
		}
		err = tx.QueryRow(ctx, `
			update tenants
			set name = coalesce($2, name), status = coalesce($3, status), updated_at = now()
			where slug = $1
			returning id, slug, name, status, created_at, updated_at`, slug, name, status).
			Scan(&after.ID, &after.Slug, &after.Name, &after.Status, &after.CreatedAt, &after.UpdatedAt)
		if err != nil {
			return mapError(err)
		}
		if err := touchRevision(ctx, tx); err != nil {
			return err
		}
		return audit(ctx, tx, actor, "tenant.update", "tenant", slug, before, after)
	})
	if err != nil {
		return Tenant{}, err
	}
	s.notify(ctx)
	return after, nil
}

// ListKeys returns the keys of a tenant, newest first, including revoked ones
// so operators can audit history.
func (s *Service) ListKeys(ctx context.Context, slug string) ([]APIKey, error) {
	if _, err := s.GetTenant(ctx, slug); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `
		select k.id, t.slug, k.name, k.key_prefix, k.scopes, k.expires_at, k.revoked_at, k.created_at
		from api_keys k
		join tenants t on t.id = k.tenant_id
		where t.slug = $1
		order by k.created_at desc`, slug)
	if err != nil {
		return nil, sanitizeError(err)
	}
	defer rows.Close()
	keys := make([]APIKey, 0)
	for rows.Next() {
		var key APIKey
		if err := rows.Scan(&key.ID, &key.Tenant, &key.Name, &key.Prefix, &key.Scopes, &key.ExpiresAt, &key.RevokedAt, &key.CreatedAt); err != nil {
			return nil, sanitizeError(err)
		}
		keys = append(keys, key)
	}
	return keys, sanitizeError(rows.Err())
}

// CreateKey generates a credential, stores only its SHA-256 hash, and returns
// the plaintext exactly once.
func (s *Service) CreateKey(ctx context.Context, actor, slug, name string, scopes []string, expiresAt *time.Time) (CreatedKey, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 128 {
		return CreatedKey{}, fmt.Errorf("%w: name must be 1..128 characters", ErrInvalid)
	}
	if err := ValidateScopes(scopes); err != nil {
		return CreatedKey{}, err
	}
	if expiresAt != nil && !expiresAt.After(time.Now()) {
		return CreatedKey{}, fmt.Errorf("%w: expires_at must be in the future", ErrInvalid)
	}
	raw, prefix, hash, err := GenerateKey()
	if err != nil {
		return CreatedKey{}, err
	}
	var created CreatedKey
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		tenantID, err := activeTenantID(ctx, tx, slug)
		if err != nil {
			return err
		}
		err = tx.QueryRow(ctx, `
			insert into api_keys (tenant_id, name, key_hash, key_prefix, scopes, expires_at)
			values ($1, $2, decode($3, 'hex'), $4, $5, $6)
			returning id, name, key_prefix, scopes, expires_at, created_at`,
			tenantID, name, hash, prefix, scopes, expiresAt).
			Scan(&created.ID, &created.Name, &created.Prefix, &created.Scopes, &created.ExpiresAt, &created.CreatedAt)
		if err != nil {
			return mapError(err)
		}
		created.Tenant = slug
		created.Plaintext = raw
		if err := touchRevision(ctx, tx); err != nil {
			return err
		}
		after := map[string]any{
			"id":         created.ID,
			"name":       created.Name,
			"prefix":     created.Prefix,
			"scopes":     created.Scopes,
			"expires_at": created.ExpiresAt,
		}
		return audit(ctx, tx, actor, "api_key.create", "api_key", created.ID, nil, after)
	})
	if err != nil {
		return CreatedKey{}, err
	}
	s.notify(ctx)
	return created, nil
}

// RevokeKey marks a key revoked. Revocation propagates on the next poll.
func (s *Service) RevokeKey(ctx context.Context, actor, slug, id string) error {
	if !isUUID(id) {
		return fmt.Errorf("%w: key id must be a UUID", ErrInvalid)
	}
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			update api_keys
			set revoked_at = now()
			where id = $1 and (revoked_at is null or revoked_at > now())
			  and tenant_id = (select id from tenants where slug = $2)`, id, slug)
		if err != nil {
			return sanitizeError(err)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		if err := touchRevision(ctx, tx); err != nil {
			return err
		}
		return audit(ctx, tx, actor, "api_key.revoke", "api_key", id, nil, map[string]any{"revoked": true})
	})
	if err != nil {
		return err
	}
	s.notify(ctx)
	return nil
}

// RotateKey creates a replacement with the same name, scopes and expiry and
// schedules the old key to stop authenticating after overlap. A zero overlap
// revokes the old key immediately; a positive overlap gives clients a window to
// deploy the new credential. Both changes commit atomically.
func (s *Service) RotateKey(ctx context.Context, actor, slug, id string, overlap time.Duration) (CreatedKey, error) {
	if !isUUID(id) {
		return CreatedKey{}, fmt.Errorf("%w: key id must be a UUID", ErrInvalid)
	}
	if overlap < 0 || overlap > maxRotationOverlap {
		return CreatedKey{}, fmt.Errorf("%w: overlap must be between 0 and %s", ErrInvalid, maxRotationOverlap)
	}
	retireAt := time.Now().Add(overlap)
	raw, prefix, hash, err := GenerateKey()
	if err != nil {
		return CreatedKey{}, err
	}
	var created CreatedKey
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		tenantID, err := activeTenantID(ctx, tx, slug)
		if err != nil {
			return err
		}
		var name string
		var scopes []string
		var expiresAt *time.Time
		err = tx.QueryRow(ctx, `
			select name, scopes, expires_at
			from api_keys
			where id = $1 and tenant_id = $2
			  and (revoked_at is null or revoked_at > now())
			for update`, id, tenantID).Scan(&name, &scopes, &expiresAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return sanitizeError(err)
		}
		// Copying a past expiry would issue a key that Credentials() never
		// serves: fail before touching the source or inserting anything.
		if expiresAt != nil && !expiresAt.After(time.Now()) {
			return fmt.Errorf("%w: source key expired at %s; create a new key instead", ErrInvalid, expiresAt.UTC().Format(time.RFC3339))
		}
		if _, err := tx.Exec(ctx, `update api_keys set revoked_at = $2 where id = $1`, id, retireAt); err != nil {
			return sanitizeError(err)
		}
		err = tx.QueryRow(ctx, `
			insert into api_keys (tenant_id, name, key_hash, key_prefix, scopes, expires_at)
			values ($1, $2, decode($3, 'hex'), $4, $5, $6)
			returning id, name, key_prefix, scopes, expires_at, created_at`,
			tenantID, name, hash, prefix, scopes, expiresAt).
			Scan(&created.ID, &created.Name, &created.Prefix, &created.Scopes, &created.ExpiresAt, &created.CreatedAt)
		if err != nil {
			return mapError(err)
		}
		created.Tenant = slug
		created.Plaintext = raw
		if overlap > 0 {
			created.PreviousKeyRetiresAt = &retireAt
		}
		if err := touchRevision(ctx, tx); err != nil {
			return err
		}
		return audit(ctx, tx, actor, "api_key.rotate", "api_key", created.ID,
			map[string]any{"revoked_id": id, "retire_at": retireAt},
			map[string]any{"id": created.ID, "name": created.Name, "prefix": created.Prefix})
	})
	if err != nil {
		return CreatedKey{}, err
	}
	s.notify(ctx)
	return created, nil
}

// Credentials returns the active key set for the data plane. Hashes are the
// plain SHA-256 hex form understood by auth.Store.ReloadCredentials.
func (s *Service) Credentials(ctx context.Context) ([]auth.Credential, error) {
	rows, err := s.pool.Query(ctx, `
		select t.slug, k.key_hash, k.scopes, k.expires_at
		from api_keys k
		join tenants t on t.id = k.tenant_id
		where (k.revoked_at is null or k.revoked_at > now())
		  and t.status = 'active'
		  and (k.expires_at is null or k.expires_at > now())`)
	if err != nil {
		return nil, sanitizeError(err)
	}
	defer rows.Close()
	credentials := make([]auth.Credential, 0)
	for rows.Next() {
		var tenant string
		var hash []byte
		var scopes []string
		var expiresAt *time.Time
		if err := rows.Scan(&tenant, &hash, &scopes, &expiresAt); err != nil {
			return nil, sanitizeError(err)
		}
		credentials = append(credentials, auth.Credential{
			Tenant:    tenant,
			Hash:      hex.EncodeToString(hash),
			Scopes:    scopes,
			ExpiresAt: expiresAt,
		})
	}
	return credentials, sanitizeError(rows.Err())
}

// Revision returns the current control-plane revision. Replicas poll it and
// reload credentials when it changes.
func (s *Service) Revision(ctx context.Context) (int64, error) {
	var revision int64
	err := s.pool.QueryRow(ctx, `select revision from control_plane_state where id = 1`).Scan(&revision)
	return revision, sanitizeError(err)
}

// ValidateSlug enforces the tenant identity used in keys and ledger rows.
func ValidateSlug(slug string) error {
	if !slugPattern.MatchString(slug) {
		return fmt.Errorf("%w: slug must be 2..63 characters of lowercase letters, digits and '-', starting and ending with a letter or digit", ErrInvalid)
	}
	return nil
}

// ValidateStatus accepts the three tenant states.
func ValidateStatus(status string) error {
	switch status {
	case "active", "suspended", "closed":
		return nil
	default:
		return fmt.Errorf("%w: status must be active, suspended or closed", ErrInvalid)
	}
}

// ValidateScopes rejects empty lists and unknown scopes, matching config
// validation so a DB-created key cannot silently grant nothing or a typo.
func ValidateScopes(scopes []string) error {
	if len(scopes) == 0 {
		return fmt.Errorf("%w: scopes must not be empty", ErrInvalid)
	}
	for _, scope := range scopes {
		if !config.IsValidScope(scope) {
			return fmt.Errorf("%w: unknown scope %q", ErrInvalid, scope)
		}
	}
	return nil
}

// GenerateKey returns a 256-bit random credential, its display prefix and its
// SHA-256 hash. The plaintext is never persisted.
func GenerateKey() (raw, prefix, hash string, err error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", "", "", fmt.Errorf("generate api key: %w", err)
	}
	raw = "gw_" + base64.RawURLEncoding.EncodeToString(buf)
	prefix = raw[:12]
	hash = auth.HashKeySHA256(raw)
	return raw, prefix, hash, nil
}

// maxRotationOverlap bounds how long an old key can keep working after a
// rotation. Longer windows defeat the purpose of rotation.
const maxRotationOverlap = 24 * time.Hour

var (
	slugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,61}[a-z0-9]$`)
	uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
)

func isUUID(value string) bool { return uuidPattern.MatchString(value) }

func activeTenantID(ctx context.Context, tx pgx.Tx, slug string) (string, error) {
	var id, status string
	err := tx.QueryRow(ctx, `select id, status from tenants where slug = $1`, slug).Scan(&id, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", sanitizeError(err)
	}
	if status != "active" {
		return "", fmt.Errorf("%w: tenant %q is %s", ErrInvalid, slug, status)
	}
	return id, nil
}

func touchRevision(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `
		insert into control_plane_state (id, revision, updated_at)
		values (1, 1, now())
		on conflict (id) do update
		set revision = control_plane_state.revision + 1, updated_at = now()`)
	return sanitizeError(err)
}

func audit(ctx context.Context, tx pgx.Tx, actor, action, targetType, targetID string, before, after any) error {
	if strings.TrimSpace(actor) == "" {
		actor = "anonymous"
	}
	var beforeJSON, afterJSON []byte
	var err error
	if before != nil {
		if beforeJSON, err = json.Marshal(before); err != nil {
			return fmt.Errorf("marshal audit before: %w", err)
		}
	}
	if after != nil {
		if afterJSON, err = json.Marshal(after); err != nil {
			return fmt.Errorf("marshal audit after: %w", err)
		}
	}
	_, err = tx.Exec(ctx, `
		insert into audit_log (actor, action, target_type, target_id, before, after)
		values ($1, $2, $3, $4, $5, $6)`, actor, action, targetType, targetID, beforeJSON, afterJSON)
	return sanitizeError(err)
}

func mapError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return ErrConflict
	}
	if errors.As(err, &pgErr) && pgErr.Code == "22P02" {
		return fmt.Errorf("%w: invalid UUID or value", ErrInvalid)
	}
	return sanitizeError(err)
}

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
