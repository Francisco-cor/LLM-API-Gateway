package controlplane

import (
	"strings"
	"testing"

	"github.com/Francisco-cor/LLM-API-Gateway/internal/auth"
)

func TestValidateSlug(t *testing.T) {
	valid := []string{"ac", "acme", "acme-2", "a1"}
	for _, slug := range valid {
		if err := ValidateSlug(slug); err != nil {
			t.Errorf("ValidateSlug(%q) = %v", slug, err)
		}
	}
	invalid := []string{"", "A", "ACME", "-acme", "acme-", "acme_2", strings.Repeat("a", 64)}
	for _, slug := range invalid {
		if err := ValidateSlug(slug); err == nil {
			t.Errorf("ValidateSlug(%q) accepted", slug)
		}
	}
}

func TestValidateStatus(t *testing.T) {
	for _, status := range []string{"active", "suspended", "closed"} {
		if err := ValidateStatus(status); err != nil {
			t.Errorf("ValidateStatus(%q) = %v", status, err)
		}
	}
	for _, status := range []string{"", "Active", "deleted"} {
		if err := ValidateStatus(status); err == nil {
			t.Errorf("ValidateStatus(%q) accepted", status)
		}
	}
}

func TestValidateScopes(t *testing.T) {
	if err := ValidateScopes([]string{"chat:write", "models:read"}); err != nil {
		t.Fatalf("valid scopes rejected: %v", err)
	}
	if err := ValidateScopes([]string{"*"}); err != nil {
		t.Fatalf("wildcard scope rejected: %v", err)
	}
	if err := ValidateScopes(nil); err == nil {
		t.Fatal("empty scopes accepted")
	}
	if err := ValidateScopes([]string{"chats:write"}); err == nil {
		t.Fatal("unknown scope accepted")
	}
}

func TestGenerateKeyShape(t *testing.T) {
	raw, prefix, hash, err := GenerateKey()
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	if !strings.HasPrefix(raw, "gw_") || len(raw) != 46 {
		t.Fatalf("raw key = %q", raw)
	}
	if prefix != raw[:12] {
		t.Fatalf("prefix = %q, want %q", prefix, raw[:12])
	}
	if hash != auth.HashKeySHA256(raw) {
		t.Fatal("hash does not match SHA-256 of the plaintext")
	}
	if strings.Contains(hash, raw) {
		t.Fatal("hash contains plaintext")
	}
	other, _, _, err := GenerateKey()
	if err != nil {
		t.Fatalf("second GenerateKey: %v", err)
	}
	if other == raw {
		t.Fatal("GenerateKey returned a duplicate")
	}
}
