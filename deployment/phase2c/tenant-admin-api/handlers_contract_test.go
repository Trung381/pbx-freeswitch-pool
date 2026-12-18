package main

// Phase 2m handler contract audit.
//
// Table-driven coverage for the "panic-free on garbage input + correct
// method / auth gate on every mux route" class of regressions. Does not
// touch Postgres, ESL, MinIO or WireGuard: the mux is hit directly with
// a bare *httptest.ResponseRecorder so handlers that need a DB pool must
// short-circuit on the auth check first.

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// muxUnderTest reconstructs just the registered routes (without touching
// db / esl). We rely on the fact that main.go wires every handler behind
// s.needAuth / s.needPortalAuth, so without a session cookie each endpoint
// should yield 401 / 403 / 405 / 404 — never 500 and never a panic.
//
// This test is intentionally cheap: it requires no fixtures and doubles
// as documentation of the current route set.

var expectedRoutes = []struct {
	path   string
	method string
	// Any status code in this set is acceptable for an unauthenticated probe.
	wantAny map[int]bool
}{
	// Login GET must reject method before touching the (nil) DB pool.
	{path: "/api/login", method: http.MethodGet, wantAny: map[int]bool{405: true}},
	// Note: /api/healthz, POST /api/login and POST /api/portal/login all
	// touch the DB on the happy path. Exercise them in the browser-
	// driven suite (web/test/crud_e2e.mjs), which runs against a real
	// Postgres; keeping them here would require a stub pool.

	// Auth-gated endpoints must return 401 without a session.
	{path: "/api/me", method: http.MethodGet, wantAny: map[int]bool{401: true}},
	{path: "/api/tenants", method: http.MethodGet, wantAny: map[int]bool{401: true}},
	{path: "/api/tenants/1", method: http.MethodGet, wantAny: map[int]bool{401: true}},
	{path: "/api/dashboard", method: http.MethodGet, wantAny: map[int]bool{401: true}},
	{path: "/api/audit", method: http.MethodGet, wantAny: map[int]bool{401: true}},
	{path: "/api/admin-users", method: http.MethodGet, wantAny: map[int]bool{401: true}},
	{path: "/api/calls/live", method: http.MethodGet, wantAny: map[int]bool{401: true}},
	{path: "/api/recording-usage", method: http.MethodGet, wantAny: map[int]bool{401: true}},
	{path: "/api/vpn/status", method: http.MethodGet, wantAny: map[int]bool{401: true}},
	// Enroll is public; must handle a bogus body cleanly.
	{path: "/api/vpn/enroll", method: http.MethodPost, wantAny: map[int]bool{400: true, 404: true}},
	// Portal auth gate.
	{path: "/api/portal/me", method: http.MethodGet, wantAny: map[int]bool{401: true}},
	{path: "/api/portal/cdr", method: http.MethodGet, wantAny: map[int]bool{401: true}},
	{path: "/api/portal/recordings", method: http.MethodGet, wantAny: map[int]bool{401: true}},
	{path: "/api/portal/vpn/code", method: http.MethodPost, wantAny: map[int]bool{401: true}},
}

func TestRouteContract_NoAuth(t *testing.T) {
	if testing.Short() {
		t.Skip("short")
	}
	// A nil pool would panic on first DB access, so any handler that
	// reaches a query without the auth short-circuit is a bug. We give
	// the server a nil pool deliberately to prove the guard.
	s := &server{db: nil, devMode: true}
	mux := http.NewServeMux()
	// Minimum subset needed to exercise the table. main.go has the full
	// list; this test deliberately duplicates the route strings so a
	// drift between docs and wiring fails loud.
	mux.HandleFunc("/api/healthz", s.handleHealth)
	mux.HandleFunc("/api/login", s.handleLogin)
	mux.HandleFunc("/api/portal/login", s.handlePortalLogin)
	mux.HandleFunc("/api/me", s.needAuth(s.handleMe))
	mux.HandleFunc("/api/tenants", s.needAuth(s.handleTenants))
	mux.HandleFunc("/api/tenants/", s.needAuth(s.handleTenantsItem))
	mux.HandleFunc("/api/dashboard", s.needAuth(s.handleGlobalDashboard))
	mux.HandleFunc("/api/audit", s.needAuth(s.handleAuditList))
	mux.HandleFunc("/api/admin-users", s.needAuth(s.handleAdminUsers))
	mux.HandleFunc("/api/calls/live", s.needAuth(s.handleLiveCallsGlobal))
	mux.HandleFunc("/api/recording-usage", s.needAuth(s.handleRecordingUsage))
	mux.HandleFunc("/api/vpn/status", s.needAuth(s.handleVPNStatus))
	mux.HandleFunc("/api/vpn/enroll", s.handleVPNEnroll)
	mux.HandleFunc("/api/portal/me", s.needPortalAuth(s.handlePortalMe))
	mux.HandleFunc("/api/portal/cdr", s.needPortalAuth(s.handlePortalCDR))
	mux.HandleFunc("/api/portal/recordings", s.needPortalAuth(s.handlePortalRecordings))
	mux.HandleFunc("/api/portal/vpn/code", s.needPortalAuth(s.handlePortalVPNCode))

	for _, tc := range expectedRoutes {
		tc := tc
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			body := bytes.NewBufferString(`{}`)
			req := httptest.NewRequest(tc.method, tc.path, body)
			req.Header.Set("Content-Type", "application/json")
			rr := httptest.NewRecorder()
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("panic: %v", r)
				}
			}()
			mux.ServeHTTP(rr, req)
			if !tc.wantAny[rr.Code] {
				t.Fatalf("got %d, want one of %v (body=%s)",
					rr.Code, keys(tc.wantAny), strings.TrimSpace(rr.Body.String()))
			}
		})
	}
}

func keys(m map[int]bool) []int {
	out := make([]int, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// TestLoginBadJSON exercises only the JSON-decoding gate on handleLogin:
// each case here is syntactically invalid JSON, so the decoder returns an
// error and the handler must reply 400 without ever touching the (nil) DB
// pool. Well-formed JSON with empty / wrong-type values is exercised in
// the browser-driven suite in web/test/, which runs against a real DB.
func TestLoginBadJSON(t *testing.T) {
	s := &server{db: nil}
	for i, body := range []string{``, `{`, `{"username":`, `"string not object"`, `[1,2,3]`} {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("case %d (%q) panic: %v", i, body, r)
				}
			}()
			s.handleLogin(rr, req)
		}()
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("case %d (%q) got %d body=%q", i, body, rr.Code, rr.Body.String())
		}
	}
}
