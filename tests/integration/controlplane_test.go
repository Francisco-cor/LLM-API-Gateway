//go:build integration

package integration

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Francisco-cor/LLM-API-Gateway/internal/auth"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/controlplane"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestControlPlaneTenantAndKeyLifecycle(t *testing.T) {
	url := postgresURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	service, err := controlplane.Open(ctx, url, nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer service.Close()
	if err := service.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatalf("query pool: %v", err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, "truncate audit_log, api_keys, tenants restart identity cascade"); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	if _, err := pool.Exec(ctx, "update control_plane_state set revision = 0"); err != nil {
		t.Fatalf("reset revision: %v", err)
	}

	if _, err := service.CreateTenant(ctx, "tester", "ACME", "Acme"); !errors.Is(err, controlplane.ErrInvalid) {
		t.Fatalf("uppercase slug error = %v, want ErrInvalid", err)
	}
	tenant, err := service.CreateTenant(ctx, "tester", "acme", "Acme Inc")
	if err != nil {
		t.Fatalf("CreateTenant: %v", err)
	}
	if tenant.Slug != "acme" || tenant.Status != "active" || tenant.ID == "" {
		t.Fatalf("tenant = %+v", tenant)
	}
	if _, err := service.CreateTenant(ctx, "tester", "acme", "Duplicate"); !errors.Is(err, controlplane.ErrConflict) {
		t.Fatalf("duplicate tenant error = %v, want ErrConflict", err)
	}

	before, err := service.Revision(ctx)
	if err != nil {
		t.Fatalf("Revision: %v", err)
	}
	key, err := service.CreateKey(ctx, "tester", "acme", "prod", []string{"chat:write", "models:read"}, nil)
	if err != nil {
		t.Fatalf("CreateKey: %v", err)
	}
	if !strings.HasPrefix(key.Plaintext, "gw_") || len(key.Plaintext) < 40 {
		t.Fatalf("plaintext key = %q", key.Plaintext)
	}
	if key.Prefix != key.Plaintext[:12] {
		t.Fatalf("prefix = %q, want %q", key.Prefix, key.Plaintext[:12])
	}
	after, err := service.Revision(ctx)
	if err != nil {
		t.Fatalf("Revision: %v", err)
	}
	if after <= before {
		t.Fatalf("revision did not advance: %d -> %d", before, after)
	}

	keys, err := service.ListKeys(ctx, "acme")
	if err != nil {
		t.Fatalf("ListKeys: %v", err)
	}
	if len(keys) != 1 || keys[0].ID != key.ID || keys[0].Prefix != key.Prefix {
		t.Fatalf("keys = %+v", keys)
	}

	credentials, err := service.Credentials(ctx)
	if err != nil {
		t.Fatalf("Credentials: %v", err)
	}
	if len(credentials) != 1 || credentials[0].Tenant != "acme" || len(credentials[0].Scopes) != 2 {
		t.Fatalf("credentials = %+v", credentials)
	}
	if credentials[0].Hash == key.Plaintext {
		t.Fatal("credential hash is the plaintext key")
	}
	if credentials[0].Hash != auth.HashKeySHA256(key.Plaintext) {
		t.Fatalf("credential hash does not match SHA-256 of the plaintext")
	}

	// Suspending a tenant removes its credentials without deleting keys.
	suspended := "suspended"
	if _, err := service.UpdateTenant(ctx, "tester", "acme", nil, &suspended); err != nil {
		t.Fatalf("UpdateTenant: %v", err)
	}
	credentials, err = service.Credentials(ctx)
	if err != nil {
		t.Fatalf("Credentials after suspend: %v", err)
	}
	if len(credentials) != 0 {
		t.Fatalf("suspended tenant still has credentials: %+v", credentials)
	}
	active := "active"
	if _, err := service.UpdateTenant(ctx, "tester", "acme", nil, &active); err != nil {
		t.Fatalf("reactivate: %v", err)
	}

	if err := service.RevokeKey(ctx, "tester", "acme", key.ID); err != nil {
		t.Fatalf("RevokeKey: %v", err)
	}
	credentials, err = service.Credentials(ctx)
	if err != nil {
		t.Fatalf("Credentials after revoke: %v", err)
	}
	if len(credentials) != 0 {
		t.Fatalf("revoked key still active: %+v", credentials)
	}
	if err := service.RevokeKey(ctx, "tester", "acme", key.ID); !errors.Is(err, controlplane.ErrNotFound) {
		t.Fatalf("second revoke error = %v, want ErrNotFound", err)
	}

	rotatedSource, err := service.CreateKey(ctx, "tester", "acme", "rotate-me", []string{"chat:write"}, nil)
	if err != nil {
		t.Fatalf("CreateKey for rotation: %v", err)
	}
	rotated, err := service.RotateKey(ctx, "tester", "acme", rotatedSource.ID, 200*time.Millisecond)
	if err != nil {
		t.Fatalf("RotateKey: %v", err)
	}
	if rotated.ID == rotatedSource.ID || rotated.Plaintext == rotatedSource.Plaintext {
		t.Fatalf("rotation did not create a new key: %+v", rotated)
	}
	credentials, err = service.Credentials(ctx)
	if err != nil {
		t.Fatalf("Credentials after rotate: %v", err)
	}
	if len(credentials) != 2 {
		t.Fatalf("credentials during overlap = %+v, want old and new", credentials)
	}
	time.Sleep(300 * time.Millisecond)
	credentials, err = service.Credentials(ctx)
	if err != nil {
		t.Fatalf("Credentials after overlap: %v", err)
	}
	if len(credentials) != 1 {
		t.Fatalf("credentials after overlap = %+v, want one", credentials)
	}

	var auditCount int
	if err := pool.QueryRow(ctx, "select count(*) from audit_log").Scan(&auditCount); err != nil {
		t.Fatalf("audit count: %v", err)
	}
	if auditCount < 5 {
		t.Fatalf("audit rows = %d, want at least 5", auditCount)
	}
	var leaked int
	if err := pool.QueryRow(ctx, "select count(*) from audit_log where after::text like '%' || $1 || '%'", rotated.Plaintext).Scan(&leaked); err != nil {
		t.Fatalf("audit leak query: %v", err)
	}
	if leaked != 0 {
		t.Fatal("audit_log contains plaintext key material")
	}
}

func TestControlPlaneRotateKeyRefusesExpiredSource(t *testing.T) {
	url := postgresURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	service, err := controlplane.Open(ctx, url, nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer service.Close()
	if err := service.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatalf("query pool: %v", err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, "truncate audit_log, api_keys, tenants restart identity cascade"); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	if _, err := pool.Exec(ctx, "update control_plane_state set revision = 0"); err != nil {
		t.Fatalf("reset revision: %v", err)
	}

	slug := "expired-rot"
	if _, err := service.CreateTenant(ctx, "tester", slug, "Expired rotation"); err != nil {
		t.Fatalf("CreateTenant: %v", err)
	}
	keyCount := func() int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `
			select count(*) from api_keys k
			join tenants t on t.id = k.tenant_id
			where t.slug = $1`, slug).Scan(&n); err != nil {
			t.Fatalf("count keys: %v", err)
		}
		return n
	}

	// Create a valid key and then age it in the database, bypassing the
	// future-expiry check in CreateKey.
	future := time.Now().Add(time.Hour)
	source, err := service.CreateKey(ctx, "tester", slug, "prod", []string{"chat:write"}, &future)
	if err != nil {
		t.Fatalf("CreateKey: %v", err)
	}
	if _, err := pool.Exec(ctx, "update api_keys set expires_at = $2 where id = $1", source.ID, time.Now().Add(-time.Hour)); err != nil {
		t.Fatalf("age key: %v", err)
	}

	before := keyCount()
	rotated, err := service.RotateKey(ctx, "tester", slug, source.ID, 0)
	if !errors.Is(err, controlplane.ErrInvalid) {
		t.Fatalf("RotateKey error = %v, want ErrInvalid", err)
	}
	if rotated.ID != "" || rotated.Plaintext != "" {
		t.Fatalf("expired rotation returned a credential: %+v", rotated)
	}
	if !strings.Contains(err.Error(), "expired") || !strings.Contains(err.Error(), "create a new key") {
		t.Fatalf("error %q is not actionable", err)
	}
	if after := keyCount(); after != before {
		t.Fatalf("keys after refused rotation = %d, want %d", after, before)
	}
	credentials, err := service.Credentials(ctx)
	if err != nil {
		t.Fatalf("Credentials: %v", err)
	}
	store := auth.New(nil)
	store.ReloadCredentials(credentials)
	if _, ok := store.Authenticate(source.Plaintext); ok {
		t.Fatal("expired source key authenticates")
	}

	// A live key still rotates, and the replacement inherits its expiry and
	// authenticates immediately.
	validExpiry := time.Now().Add(24 * time.Hour)
	valid, err := service.CreateKey(ctx, "tester", slug, "live", []string{"chat:write"}, &validExpiry)
	if err != nil {
		t.Fatalf("CreateKey valid: %v", err)
	}
	replacement, err := service.RotateKey(ctx, "tester", slug, valid.ID, 0)
	if err != nil {
		t.Fatalf("RotateKey valid: %v", err)
	}
	if replacement.ExpiresAt == nil || !replacement.ExpiresAt.Equal(*valid.ExpiresAt) {
		t.Fatalf("replacement expiry = %v, want %v", replacement.ExpiresAt, valid.ExpiresAt)
	}
	credentials, err = service.Credentials(ctx)
	if err != nil {
		t.Fatalf("Credentials after valid rotation: %v", err)
	}
	store.ReloadCredentials(credentials)
	if _, ok := store.Authenticate(replacement.Plaintext); !ok {
		t.Fatal("replacement key does not authenticate")
	}
	if _, ok := store.Authenticate(valid.Plaintext); ok {
		t.Fatal("source key still authenticates after a zero-overlap rotation")
	}
}
