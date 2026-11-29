package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"sync/atomic"
	"time"

	"github.com/Francisco-cor/LLM-API-Gateway/internal/config"
)

// Key represents a validated API key with metadata.
type Key struct {
	Tenant    string
	Scopes    []string
	ExpiresAt *time.Time
	hash      string
}

// Store holds API keys hashed for constant-time comparison and supports
// hot-reload. Keys and pepper are published together as one immutable
// snapshot: a rotation can never be observed with a hash table built by the
// previous pepper, which would transiently reject valid credentials.
type Store struct {
	snapshot atomic.Pointer[storeSnapshot]
}

type storeSnapshot struct {
	keys map[string]*Key // hash -> Key, computed with the current pepper
	// credentials come from the Postgres control plane. They are hashed with
	// plain SHA-256 so rotating auth.key_pepper does not invalidate keys that
	// were generated and stored in the database. Generated keys carry 256 bits
	// of entropy, so a pepper adds no meaningful protection there.
	credentials map[string]*Key // sha256 hex -> Key
	pepper      string
}

// Credential is a pre-hashed API key supplied by an external control plane.
// Hash is the lowercase hex SHA-256 of the raw key. The gateway never receives
// or stores the plaintext for these keys after creation.
type Credential struct {
	Tenant    string
	Scopes    []string
	ExpiresAt *time.Time
	Hash      string
}

// New creates a Store from config keys. Unexpanded env var keys (${...}) are
// ignored.
func New(keys []config.APIKeyConfig) *Store {
	return NewWithPepper(keys, "")
}

// NewWithPepper is New with an optional HMAC-SHA256 pepper. An empty pepper
// keeps the historical plain SHA-256 hash. Changing the pepper invalidates
// existing hashes, which is fine because keys are re-hashed on every reload.
func NewWithPepper(keys []config.APIKeyConfig, pepper string) *Store {
	s := &Store{}
	s.ReloadWithPepper(keys, pepper)
	return s
}

// Reload atomically replaces keys (for SIGHUP / admin reload), preserving the
// current pepper.
func (s *Store) Reload(keys []config.APIKeyConfig) {
	pepper := ""
	if snap := s.snapshot.Load(); snap != nil {
		pepper = snap.pepper
	}
	s.ReloadWithPepper(keys, pepper)
}

// ReloadWithPepper swaps both the key set and the pepper in one atomic step so
// a reload can never authenticate against a half-updated hash table.
func (s *Store) ReloadWithPepper(keys []config.APIKeyConfig, pepper string) {
	// External credentials are pepper-independent; preserve them across a
	// config reload instead of dropping DB-managed keys.
	var credentials map[string]*Key
	if previous := s.snapshot.Load(); previous != nil {
		credentials = previous.credentials
	}
	m := make(map[string]*Key, len(keys))
	for _, k := range keys {
		if k.Key == "" || isPlaceholder(k.Key) {
			continue
		}
		h := hashKey(k.Key, pepper)
		m[h] = &Key{
			Tenant:    k.Tenant,
			Scopes:    append([]string(nil), k.Scopes...),
			ExpiresAt: k.ExpiresAt,
			hash:      h,
		}
	}
	s.snapshot.Store(&storeSnapshot{keys: m, credentials: credentials, pepper: pepper})
}

// ReloadCredentials atomically replaces the control-plane credential set while
// preserving the static config keys and the current pepper.
func (s *Store) ReloadCredentials(credentials []Credential) {
	m := make(map[string]*Key, len(credentials))
	for _, c := range credentials {
		if c.Hash == "" || c.Tenant == "" {
			continue
		}
		m[c.Hash] = &Key{
			Tenant:    c.Tenant,
			Scopes:    append([]string(nil), c.Scopes...),
			ExpiresAt: c.ExpiresAt,
			hash:      c.Hash,
		}
	}
	snapshot := &storeSnapshot{credentials: m}
	if previous := s.snapshot.Load(); previous != nil {
		snapshot.keys = previous.keys
		snapshot.pepper = previous.pepper
	}
	s.snapshot.Store(snapshot)
}

// Authenticate checks if rawKey is valid, not expired, and returns its Key.
func (s *Store) Authenticate(rawKey string) (*Key, bool) {
	snap := s.snapshot.Load()
	if snap == nil {
		return nil, false
	}
	h := hashKey(rawKey, snap.pepper)
	if k, ok := snap.keys[h]; ok {
		return validKey(k, h)
	}
	rawHash := sha256Hex(rawKey)
	if k, ok := snap.credentials[rawHash]; ok {
		return validKey(k, rawHash)
	}
	// constant-time miss to avoid timing side-channel on existence
	dummy := hashKey("dummy", snap.pepper)
	subtle.ConstantTimeCompare([]byte(h), []byte(dummy))
	return nil, false
}

func validKey(k *Key, presentedHash string) (*Key, bool) {
	if k.ExpiresAt != nil && time.Now().After(*k.ExpiresAt) {
		return nil, false
	}
	// subtle compare hash again (defense in depth)
	if subtle.ConstantTimeCompare([]byte(presentedHash), []byte(k.hash)) != 1 {
		return nil, false
	}
	return k, true
}

// HasScope reports whether key has scope. An empty scope list grants nothing;
// full access must be explicit ("*"). auth.enabled with require_scopes (the
// default) rejects empty scope lists at config validation time.
func (k *Key) HasScope(scope string) bool {
	if scope == "" {
		return true
	}
	for _, s := range k.Scopes {
		if s == scope || s == "*" {
			return true
		}
	}
	return false
}

func hashKey(key, pepper string) string {
	if pepper == "" {
		return sha256Hex(key)
	}
	mac := hmac.New(sha256.New, []byte(pepper))
	mac.Write([]byte(key))
	return hex.EncodeToString(mac.Sum(nil))
}

func sha256Hex(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// HashKeySHA256 is the hash format used for control-plane generated keys.
// It is exported so key creation and verification share one implementation.
func HashKeySHA256(key string) string {
	return sha256Hex(key)
}

func isPlaceholder(v string) bool {
	return len(v) > 3 && v[:2] == "${" && v[len(v)-1] == '}'
}
