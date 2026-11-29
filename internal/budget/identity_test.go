package budget

import (
	"strings"
	"testing"
)

func TestEmptyTenantUsesOneAnonymousBucket(t *testing.T) {
	mgr := NewConfiguredWithStoreOptions(true, 10, 0, 0, nil, Options{})

	reservation, err := mgr.Reserve("", 10, 0)
	if err != nil || reservation == nil {
		t.Fatalf("reserve anonymous quota: %v, %v", reservation, err)
	}
	if _, err := mgr.Reserve("", 1, 0); err == nil {
		t.Fatal("anonymous bucket admitted quota above the limit")
	}
	if err := mgr.Check(""); err == nil {
		t.Fatal("Check allowed a fully reserved anonymous budget")
	}
	// An explicit "anonymous" tenant shares the same bucket; the empty string
	// is no longer an unaccounted bypass.
	if err := mgr.Check(AnonymousTenant); err == nil {
		t.Fatal("explicit anonymous tenant did not share the empty-tenant bucket")
	}

	reservation.Cancel()
	again, err := mgr.Reserve(AnonymousTenant, 10, 0)
	if err != nil || again == nil {
		t.Fatalf("anonymous quota not reusable after cancel: %v, %v", again, err)
	}
	again.Cancel()
}

func TestEmptyTenantAdjustIsAccounted(t *testing.T) {
	mgr := NewConfiguredWithStoreOptions(true, 10, 0, 0, nil, Options{})
	if err := mgr.Adjust("", 10, 0); err != nil {
		t.Fatalf("adjust anonymous usage: %v", err)
	}
	if err := mgr.Check(""); err == nil {
		t.Fatal("recorded anonymous usage was not enforced")
	}
	if metrics := mgr.MetricsSnapshot(); metrics.FailedCommits != 0 {
		t.Fatalf("FailedCommits = %d, want 0", metrics.FailedCommits)
	}
}

func TestNormalizeTenantBoundsAndMarksAnonymous(t *testing.T) {
	if got := normalizeTenant(""); got != AnonymousTenant {
		t.Fatalf("normalizeTenant(\"\") = %q, want %q", got, AnonymousTenant)
	}
	if got := normalizeTenant("   "); got != AnonymousTenant {
		t.Fatalf("normalizeTenant(whitespace) = %q, want %q", got, AnonymousTenant)
	}
	if got := normalizeTenant("tenant-a"); got != "tenant-a" {
		t.Fatalf("normalizeTenant(short) = %q, want tenant-a", got)
	}

	long := strings.Repeat("a", maxTenantBytes+1)
	hashed := normalizeTenant(long)
	if !strings.HasPrefix(hashed, "sha256:") {
		t.Fatalf("normalizeTenant(long) = %q, want a sha256 identity", hashed)
	}
	if hashed != normalizeTenant(long) {
		t.Fatal("long-identity normalization is not deterministic")
	}
	if hashed == long[:maxTenantBytes] {
		t.Fatal("long identity was silently truncated")
	}
}
