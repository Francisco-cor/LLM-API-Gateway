package admin

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Francisco-cor/LLM-API-Gateway/internal/controlplane"
)

// maxControlPlaneBody bounds admin CRUD payloads. Tenant/key metadata is tiny;
// a larger body is a mistake or an attempt to exhaust memory.
const maxControlPlaneBody = 1 << 20

func (s *Server) registerControlPlaneRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /admin/tenants", s.handleListTenants)
	mux.HandleFunc("POST /admin/tenants", s.handleCreateTenant)
	mux.HandleFunc("GET /admin/tenants/{slug}", s.handleGetTenant)
	mux.HandleFunc("PATCH /admin/tenants/{slug}", s.handleUpdateTenant)
	mux.HandleFunc("GET /admin/tenants/{slug}/keys", s.handleListKeys)
	mux.HandleFunc("POST /admin/tenants/{slug}/keys", s.handleCreateKey)
	mux.HandleFunc("DELETE /admin/tenants/{slug}/keys/{id}", s.handleRevokeKey)
	mux.HandleFunc("POST /admin/tenants/{slug}/keys/{id}/rotate", s.handleRotateKey)
}

func (s *Server) controlPlaneService() ControlPlane {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.controlPlane
}

func writeControlPlaneJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeControlPlaneError(w http.ResponseWriter, status int, message string) {
	writeControlPlaneJSON(w, status, map[string]string{"error": message})
}

// writeControlPlaneServiceError maps store errors onto the admin error shape.
func (s *Server) writeControlPlaneServiceError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, controlplane.ErrNotFound):
		writeControlPlaneError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, controlplane.ErrConflict):
		writeControlPlaneError(w, http.StatusConflict, err.Error())
	case errors.Is(err, controlplane.ErrInvalid):
		writeControlPlaneError(w, http.StatusBadRequest, err.Error())
	default:
		s.log.Error("control plane operation failed", "error", err)
		writeControlPlaneError(w, http.StatusInternalServerError, "control plane operation failed")
	}
}

func decodeControlPlaneBody(w http.ResponseWriter, r *http.Request, target any) bool {
	decoder := json.NewDecoder(io.LimitReader(r.Body, maxControlPlaneBody))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		writeControlPlaneError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return false
	}
	return true
}

func (s *Server) handleListTenants(w http.ResponseWriter, r *http.Request) {
	tenants, err := s.controlPlaneService().ListTenants(r.Context())
	if err != nil {
		s.writeControlPlaneServiceError(w, err)
		return
	}
	writeControlPlaneJSON(w, http.StatusOK, map[string]any{"tenants": tenants})
}

type createTenantRequest struct {
	Slug string `json:"slug"`
	Name string `json:"name"`
}

func (s *Server) handleCreateTenant(w http.ResponseWriter, r *http.Request) {
	var request createTenantRequest
	if !decodeControlPlaneBody(w, r, &request) {
		return
	}
	tenant, err := s.controlPlaneService().CreateTenant(r.Context(), actorFromRequest(r), request.Slug, request.Name)
	if err != nil {
		s.writeControlPlaneServiceError(w, err)
		return
	}
	s.audit(r, "tenant.create", actorFromRequest(r), request.Slug)
	writeControlPlaneJSON(w, http.StatusCreated, tenant)
}

func (s *Server) handleGetTenant(w http.ResponseWriter, r *http.Request) {
	tenant, err := s.controlPlaneService().GetTenant(r.Context(), r.PathValue("slug"))
	if err != nil {
		s.writeControlPlaneServiceError(w, err)
		return
	}
	writeControlPlaneJSON(w, http.StatusOK, tenant)
}

type updateTenantRequest struct {
	Name   *string `json:"name"`
	Status *string `json:"status"`
}

func (s *Server) handleUpdateTenant(w http.ResponseWriter, r *http.Request) {
	var request updateTenantRequest
	if !decodeControlPlaneBody(w, r, &request) {
		return
	}
	if request.Name == nil && request.Status == nil {
		writeControlPlaneError(w, http.StatusBadRequest, "name or status is required")
		return
	}
	slug := r.PathValue("slug")
	tenant, err := s.controlPlaneService().UpdateTenant(r.Context(), actorFromRequest(r), slug, request.Name, request.Status)
	if err != nil {
		s.writeControlPlaneServiceError(w, err)
		return
	}
	s.audit(r, "tenant.update", actorFromRequest(r), slug)
	writeControlPlaneJSON(w, http.StatusOK, tenant)
}

func (s *Server) handleListKeys(w http.ResponseWriter, r *http.Request) {
	keys, err := s.controlPlaneService().ListKeys(r.Context(), r.PathValue("slug"))
	if err != nil {
		s.writeControlPlaneServiceError(w, err)
		return
	}
	writeControlPlaneJSON(w, http.StatusOK, map[string]any{"keys": keys})
}

type createKeyRequest struct {
	Name      string   `json:"name"`
	Scopes    []string `json:"scopes"`
	ExpiresAt *string  `json:"expires_at"`
}

func (s *Server) handleCreateKey(w http.ResponseWriter, r *http.Request) {
	var request createKeyRequest
	if !decodeControlPlaneBody(w, r, &request) {
		return
	}
	expiresAt, ok := parseExpiresAt(w, request.ExpiresAt)
	if !ok {
		return
	}
	slug := r.PathValue("slug")
	created, err := s.controlPlaneService().CreateKey(r.Context(), actorFromRequest(r), slug, request.Name, request.Scopes, expiresAt)
	if err != nil {
		s.writeControlPlaneServiceError(w, err)
		return
	}
	s.audit(r, "api_key.create", actorFromRequest(r), slug+"/"+created.ID)
	writeControlPlaneJSON(w, http.StatusCreated, created)
}

func (s *Server) handleRevokeKey(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	id := r.PathValue("id")
	if err := s.controlPlaneService().RevokeKey(r.Context(), actorFromRequest(r), slug, id); err != nil {
		s.writeControlPlaneServiceError(w, err)
		return
	}
	s.audit(r, "api_key.revoke", actorFromRequest(r), slug+"/"+id)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleRotateKey(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	id := r.PathValue("id")
	overlap, err := parseRotationOverlap(r.URL.Query().Get("overlap"))
	if err != nil {
		writeControlPlaneError(w, http.StatusBadRequest, err.Error())
		return
	}
	created, err := s.controlPlaneService().RotateKey(r.Context(), actorFromRequest(r), slug, id, overlap)
	if err != nil {
		s.writeControlPlaneServiceError(w, err)
		return
	}
	s.audit(r, "api_key.rotate", actorFromRequest(r), slug+"/"+created.ID)
	writeControlPlaneJSON(w, http.StatusCreated, created)
}

// parseRotationOverlap accepts a Go duration (for example 5m) and bounds it.
func parseRotationOverlap(raw string) (time.Duration, error) {
	if strings.TrimSpace(raw) == "" {
		return 0, nil
	}
	overlap, err := time.ParseDuration(raw)
	if err != nil {
		return 0, errors.New("overlap must be a Go duration such as 5m or 1h")
	}
	if overlap < 0 || overlap > 24*time.Hour {
		return 0, errors.New("overlap must be between 0 and 24h")
	}
	return overlap, nil
}

// parseExpiresAt accepts an RFC 3339 timestamp or null/absent.
func parseExpiresAt(w http.ResponseWriter, raw *string) (*time.Time, bool) {
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return nil, true
	}
	parsed, err := time.Parse(time.RFC3339, *raw)
	if err != nil {
		writeControlPlaneError(w, http.StatusBadRequest, "expires_at must be an RFC 3339 timestamp")
		return nil, false
	}
	return &parsed, true
}

// Ensure the concrete service satisfies the admin interface at compile time.
var _ ControlPlane = (*controlplane.Service)(nil)
