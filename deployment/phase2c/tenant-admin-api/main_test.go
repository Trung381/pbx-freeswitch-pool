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
