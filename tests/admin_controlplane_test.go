package tests

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Francisco-cor/LLM-API-Gateway/internal/admin"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/config"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/controlplane"
)

type fakeControlPlane struct {
	tenants map[string]controlplane.Tenant
	keys    map[string][]controlplane.APIKey
	created int
}

func newFakeControlPlane() *fakeControlPlane {
	return &fakeControlPlane{tenants: map[string]controlplane.Tenant{}, keys: map[string][]controlplane.APIKey{}}
}

func (f *fakeControlPlane) ListTenants(context.Context) ([]controlplane.Tenant, error) {
	out := make([]controlplane.Tenant, 0, len(f.tenants))
	for _, tenant := range f.tenants {
		out = append(out, tenant)
	}
	return out, nil
}

func (f *fakeControlPlane) GetTenant(_ context.Context, slug string) (controlplane.Tenant, error) {
	tenant, ok := f.tenants[slug]
	if !ok {
		return controlplane.Tenant{}, controlplane.ErrNotFound
	}
	return tenant, nil
}

func (f *fakeControlPlane) CreateTenant(_ context.Context, _, slug, name string) (controlplane.Tenant, error) {
	if _, exists := f.tenants[slug]; exists {
		return controlplane.Tenant{}, controlplane.ErrConflict
	}
	if err := controlplane.ValidateSlug(slug); err != nil {
		return controlplane.Tenant{}, err
	}
	tenant := controlplane.Tenant{ID: "tenant-" + slug, Slug: slug, Name: name, Status: "active", CreatedAt: time.Now(), UpdatedAt: time.Now()}
	f.tenants[slug] = tenant
	return tenant, nil
}

func (f *fakeControlPlane) UpdateTenant(_ context.Context, _, slug string, name, status *string) (controlplane.Tenant, error) {
	tenant, ok := f.tenants[slug]
	if !ok {
		return controlplane.Tenant{}, controlplane.ErrNotFound
	}
	if name != nil {
		tenant.Name = *name
	}
	if status != nil {
		tenant.Status = *status
	}
	f.tenants[slug] = tenant
	return tenant, nil
}

func (f *fakeControlPlane) ListKeys(_ context.Context, slug string) ([]controlplane.APIKey, error) {
	if _, ok := f.tenants[slug]; !ok {
		return nil, controlplane.ErrNotFound
	}
	return f.keys[slug], nil
}

func (f *fakeControlPlane) CreateKey(_ context.Context, _, slug, name string, scopes []string, expiresAt *time.Time) (controlplane.CreatedKey, error) {
	if _, ok := f.tenants[slug]; !ok {
		return controlplane.CreatedKey{}, controlplane.ErrNotFound
	}
	if err := controlplane.ValidateScopes(scopes); err != nil {
		return controlplane.CreatedKey{}, err
	}
	f.created++
	key := controlplane.APIKey{
		ID:        fmt.Sprintf("key-%d", f.created),
		Tenant:    slug,
		Name:      name,
		Prefix:    "gw_testprefix",
		Scopes:    scopes,
		ExpiresAt: expiresAt,
		CreatedAt: time.Now(),
	}
	f.keys[slug] = append(f.keys[slug], key)
	return controlplane.CreatedKey{APIKey: key, Plaintext: "gw_testprefix_plaintext"}, nil
}

func (f *fakeControlPlane) RevokeKey(_ context.Context, _, slug, id string) error {
	keys, ok := f.keys[slug]
	if !ok {
		return controlplane.ErrNotFound
	}
	for i := range keys {
		if keys[i].ID == id {
			now := time.Now()
			keys[i].RevokedAt = &now
			f.keys[slug] = keys
			return nil
		}
	}
	return controlplane.ErrNotFound
}

func (f *fakeControlPlane) RotateKey(ctx context.Context, actor, slug, id string, overlap time.Duration) (controlplane.CreatedKey, error) {
	if overlap < 0 || overlap > 24*time.Hour {
		return controlplane.CreatedKey{}, controlplane.ErrInvalid
	}
	if err := f.RevokeKey(ctx, actor, slug, id); err != nil {
		return controlplane.CreatedKey{}, err
	}
	created, err := f.CreateKey(ctx, actor, slug, "rotated", []string{"chat:write"}, nil)
	if err == nil {
		retireAt := time.Now().Add(overlap)
		created.PreviousKeyRetiresAt = &retireAt
	}
	return created, err
}

func newControlPlaneAdminServer(t *testing.T, fake admin.ControlPlane, adminKey string) http.Handler {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	server := admin.New(log, adminKey, "", &config.Config{}, nil, nil, nil)
	server.SetControlPlane(fake)
	return server.Handler()
}

func adminRequest(method, path string, body string) *http.Request {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer admin-test-key")
	req.Header.Set("Content-Type", "application/json")
	return req
}

func TestAdminControlPlaneTenantCRUD(t *testing.T) {
	fake := newFakeControlPlane()
	handler := newControlPlaneAdminServer(t, fake, "admin-test-key")

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, adminRequest(http.MethodPost, "/admin/tenants", `{"slug":"acme","name":"Acme Inc"}`))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d body=%s", rec.Code, rec.Body.String())
	}
	var tenant controlplane.Tenant
	if err := json.Unmarshal(rec.Body.Bytes(), &tenant); err != nil {
		t.Fatalf("decode tenant: %v", err)
	}
	if tenant.Slug != "acme" || tenant.Name != "Acme Inc" {
		t.Fatalf("tenant = %+v", tenant)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, adminRequest(http.MethodPost, "/admin/tenants", `{"slug":"acme","name":"Duplicate"}`))
	if rec.Code != http.StatusConflict {
		t.Fatalf("duplicate status = %d body=%s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, adminRequest(http.MethodGet, "/admin/tenants/acme", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("get status = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, adminRequest(http.MethodPatch, "/admin/tenants/acme", `{"status":"suspended"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("patch status = %d body=%s", rec.Code, rec.Body.String())
	}
	if fake.tenants["acme"].Status != "suspended" {
		t.Fatalf("tenant status = %q", fake.tenants["acme"].Status)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, adminRequest(http.MethodGet, "/admin/tenants/missing", ""))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing tenant status = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, adminRequest(http.MethodPost, "/admin/tenants", `{"slug":"acme","name":"x","unknown":true}`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown field status = %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestAdminControlPlaneKeyLifecycle(t *testing.T) {
	fake := newFakeControlPlane()
	handler := newControlPlaneAdminServer(t, fake, "admin-test-key")

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, adminRequest(http.MethodPost, "/admin/tenants", `{"slug":"acme","name":"Acme"}`))
	if rec.Code != http.StatusCreated {
		t.Fatalf("tenant create status = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, adminRequest(http.MethodPost, "/admin/tenants/acme/keys",
		`{"name":"prod","scopes":["chat:write","models:read"],"expires_at":"2030-01-01T00:00:00Z"}`))
	if rec.Code != http.StatusCreated {
		t.Fatalf("key create status = %d body=%s", rec.Code, rec.Body.String())
	}
	var created controlplane.CreatedKey
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode key: %v", err)
	}
	if created.Plaintext != "gw_testprefix_plaintext" {
		t.Fatalf("plaintext = %q", created.Plaintext)
	}
	if len(created.Scopes) != 2 {
		t.Fatalf("scopes = %v", created.Scopes)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, adminRequest(http.MethodPost, "/admin/tenants/acme/keys", `{"name":"bad","scopes":["nope"]}`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid scope status = %d body=%s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, adminRequest(http.MethodGet, "/admin/tenants/acme/keys", ""))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), created.ID) {
		t.Fatalf("list keys status = %d body=%s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, adminRequest(http.MethodDelete, "/admin/tenants/acme/keys/"+created.ID, ""))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("revoke status = %d body=%s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, adminRequest(http.MethodPost, "/admin/tenants/acme/keys/"+created.ID+"/rotate?overlap=5m", ""))
	if rec.Code != http.StatusCreated {
		t.Fatalf("rotate status = %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "previous_key_retires_at") {
		t.Fatalf("rotate response lacks previous_key_retires_at: %s", rec.Body.String())
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, adminRequest(http.MethodPost, "/admin/tenants/acme/keys/"+created.ID+"/rotate?overlap=25h", ""))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("oversized overlap status = %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestAdminControlPlaneRequiresAuthAndRejectsBadJSON(t *testing.T) {
	fake := newFakeControlPlane()
	handler := newControlPlaneAdminServer(t, fake, "admin-test-key")

	req := httptest.NewRequest(http.MethodGet, "/admin/tenants", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, adminRequest(http.MethodPost, "/admin/tenants", `{"slug":`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad JSON status = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, adminRequest(http.MethodPost, "/admin/tenants/acme/keys", `{"name":"x","scopes":["chat:write"],"expires_at":"tomorrow"}`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad expiry status = %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestAdminControlPlaneServiceErrorsAreMapped(t *testing.T) {
	fake := &errorControlPlane{err: errors.New("database exploded with postgres://secret")}
	handler := newControlPlaneAdminServer(t, fake, "admin-test-key")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, adminRequest(http.MethodGet, "/admin/tenants", ""))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "postgres://") {
		t.Fatalf("internal error leaked connection details: %s", rec.Body.String())
	}
}

type errorControlPlane struct{ err error }

func (e *errorControlPlane) ListTenants(context.Context) ([]controlplane.Tenant, error) {
	return nil, e.err
}
func (e *errorControlPlane) GetTenant(context.Context, string) (controlplane.Tenant, error) {
	return controlplane.Tenant{}, e.err
}
func (e *errorControlPlane) CreateTenant(context.Context, string, string, string) (controlplane.Tenant, error) {
	return controlplane.Tenant{}, e.err
}
func (e *errorControlPlane) UpdateTenant(context.Context, string, string, *string, *string) (controlplane.Tenant, error) {
	return controlplane.Tenant{}, e.err
}
func (e *errorControlPlane) ListKeys(context.Context, string) ([]controlplane.APIKey, error) {
	return nil, e.err
}
func (e *errorControlPlane) CreateKey(context.Context, string, string, string, []string, *time.Time) (controlplane.CreatedKey, error) {
	return controlplane.CreatedKey{}, e.err
}
func (e *errorControlPlane) RevokeKey(context.Context, string, string, string) error {
	return e.err
}
func (e *errorControlPlane) RotateKey(context.Context, string, string, string, time.Duration) (controlplane.CreatedKey, error) {
	return controlplane.CreatedKey{}, e.err
}
