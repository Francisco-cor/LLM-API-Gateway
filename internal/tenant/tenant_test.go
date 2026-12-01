package tenant

import (
	"context"
	"testing"
)

func TestContextRoundTrip(t *testing.T) {
	ctx := WithContext(context.Background(), "tenant-a")
	if got := FromContext(ctx); got != "tenant-a" {
		t.Fatalf("FromContext = %q, want tenant-a", got)
	}
	if got := OrAnonymous(ctx); got != "tenant-a" {
		t.Fatalf("OrAnonymous = %q, want tenant-a", got)
	}
}

func TestMissingTenantIsEmptyAndAnonymous(t *testing.T) {
	if got := FromContext(context.Background()); got != "" {
		t.Fatalf("FromContext without tenant = %q, want empty", got)
	}
	if got := OrAnonymous(context.Background()); got != Anonymous {
		t.Fatalf("OrAnonymous without tenant = %q, want %q", got, Anonymous)
	}
	if got := OrAnonymous(WithContext(context.Background(), "")); got != Anonymous {
		t.Fatalf("OrAnonymous with empty tenant = %q, want %q", got, Anonymous)
	}
}

func TestContextIsPerRequest(t *testing.T) {
	parent := WithContext(context.Background(), "tenant-a")
	child := WithContext(context.Background(), "tenant-b")
	if got := FromContext(parent); got != "tenant-a" {
		t.Fatalf("parent tenant = %q", got)
	}
	if got := FromContext(child); got != "tenant-b" {
		t.Fatalf("child tenant = %q", got)
	}
}
