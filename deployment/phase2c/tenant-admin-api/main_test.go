package main

import (
	"net/http/httptest"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

func TestBcryptRoundTrip(t *testing.T) {
	pw := "s0mething-l0ngish!"
	h, err := bcrypt.GenerateFromPassword([]byte(pw), 10)
	if err != nil {
		t.Fatal(err)
	}
	if err := bcrypt.CompareHashAndPassword(h, []byte(pw)); err != nil {
		t.Fatalf("compare: %v", err)
	}
	if err := bcrypt.CompareHashAndPassword(h, []byte(pw+"x")); err == nil {
		t.Fatalf("expected mismatch")
	}
}

func TestTenantScope_RolePinning(t *testing.T) {
	id := 7
	cases := []struct {
		name string
		se   *session
		q    string
		want int
		err  bool
	}{
		{"super_no_filter", &session{Role: "superadmin"}, "", 0, false},
		{"super_with_filter", &session{Role: "superadmin"}, "?tenant_id=42", 42, false},
		{"super_bad_filter", &session{Role: "superadmin"}, "?tenant_id=abc", 0, true},
		{"tenant_pinned", &session{Role: "tenant_admin", TenantID: &id}, "?tenant_id=42", 7, false},
		{"tenant_no_id", &session{Role: "tenant_admin"}, "", 0, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/x"+c.q, nil)
			got, err := tenantScope(r, c.se)
			if c.err && err == nil {
				t.Fatalf("want err, got %d", got)
			}
			if !c.err && err != nil {
				t.Fatalf("unexpected err %v", err)
			}
			if got != c.want {
				t.Fatalf("got %d want %d", got, c.want)
			}
		})
	}
}

// Role × action matrix. We don't hit the DB here; we assert the decision
// each role would get for every write action the API exposes. This is the
// single source of truth the SPA mirrors in its "hide the button" logic.
func TestRoleWriteGate(t *testing.T) {
	cases := []struct {
		role string
		want bool
	}{
		{"superadmin", true},
		{"tenant_admin", true},
		{"supervisor", false},
		{"user", false},
		{"", false},
	}
	for _, c := range cases {
		if got := roleAllowsWrite(c.role); got != c.want {
			t.Fatalf("role %q: got %v want %v", c.role, got, c.want)
		}
	}
}

func TestProtectedDefaultExt(t *testing.T) {
	for _, ext := range []string{"1001", "1002", "1003", "1004", "1098", "1099"} {
		if !isProtectedDefaultExt(ext) {
			t.Errorf("expected %q to be protected", ext)
		}
	}
	for _, ext := range []string{"1000", "1100", "2000", "abc"} {
		if isProtectedDefaultExt(ext) {
			t.Errorf("expected %q NOT to be protected", ext)
		}
	}
}

// Password-generator produces enough entropy and distinct values.
func TestGeneratePassword(t *testing.T) {
	a := generatePassword()
	b := generatePassword()
	if a == b {
		t.Fatalf("passwords collided: %s / %s", a, b)
	}
	if len(a) < 12 {
		t.Fatalf("short: %d (%q)", len(a), a)
	}
}

// parseRange defaults and bounds.
func TestParseRange(t *testing.T) {
	r := httptest.NewRequest("GET", "/x", nil)
	from, to, err := parseRange(r)
	if err != nil {
		t.Fatalf("default: %v", err)
	}
	if to.Before(from) {
		t.Fatalf("to %v before from %v", to, from)
	}
	r2 := httptest.NewRequest("GET", "/x?days=today", nil)
	from2, to2, _ := parseRange(r2)
	if to2.Sub(from2).Hours() > 25 {
		t.Fatalf("today range too wide: %v", to2.Sub(from2))
	}
	r3 := httptest.NewRequest("GET", "/x?from=2026-01-01&to=2026-01-31", nil)
	from3, to3, _ := parseRange(r3)
	if from3.Year() != 2026 || to3.Year() != 2026 {
		t.Fatalf("explicit range lost: from=%v to=%v", from3, to3)
	}
}
