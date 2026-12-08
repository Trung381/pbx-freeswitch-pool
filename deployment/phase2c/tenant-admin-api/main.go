// tenant-admin-api — RBAC'd HTTP admin for the multi-tenant PBX.
//
// Runs next to custompbx-host (not inside it: this service deliberately has no
// direct hooks into the FS internals so that the observability refactor still
// in flight on main is free to move). Everything it needs lives in Postgres:
//
//   * tenant_users / tenant_sessions — login + cookie session.
//   * tenants / tenant_dids / tenant_usage_daily — the plan + metering surface.
//   * cdr / webhook_delivery_log — read-only views the dashboard renders.
//
// Two roles:
//
//   superadmin   — tenant_id IS NULL. Sees every tenant, can CRUD tenants and
//                  tenant_users, and can impersonate a tenant view.
//   tenant_admin — tenant_id = X. May only read/write rows that resolve to its
//                  own tenant. The check is in the handler; the UI merely
//                  hides what the API will refuse.
//
// The tenant for every DB row is resolved per request from the session (not
// from a URL path or a query parameter the caller could lie about).
package main

import (
	"context"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"
)

//go:embed web/*
var webFS embed.FS

type server struct {
	db        *pgxpool.Pool
	devMode   bool
	sessionTTL time.Duration
}

func main() {
	ctx := context.Background()

	dsn := envDefault("DATABASE_URL",
		"postgres://custompbx:custompbx@postgres:5432/custompbx?sslmode=disable")
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		log.Fatalf("pg connect: %v", err)
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		log.Fatalf("pg ping: %v", err)
	}

	s := &server{
		db:         pool,
		devMode:    envBool("DEV_MODE", false),
		sessionTTL: envDuration("SESSION_TTL", 12*time.Hour),
	}
	if err := s.ensureBootstrapAdmin(ctx); err != nil {
		log.Fatalf("bootstrap admin: %v", err)
	}
	s.ensureDialStringForAllDomains(ctx)

	mux := http.NewServeMux()
	// Static UI. The SPA has two routes (admin at / and end-user at /portal/)
	// that both load the same index.html; the client-side bootstrap script
	// looks at window.location to decide which app to render. Serving the
	// same file under both URLs is the simplest thing that works and does
	// not require a second embed.
	sub, _ := fs.Sub(webFS, "web")
	fileSrv := http.FileServer(http.FS(sub))
	mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/portal" || r.URL.Path == "/portal/" {
			r.URL.Path = "/"
		}
		fileSrv.ServeHTTP(w, r)
	}))
	// JSON API
	mux.HandleFunc("/api/healthz", s.handleHealth)
	mux.HandleFunc("/api/login", s.handleLogin)
	mux.HandleFunc("/api/logout", s.needAuth(s.handleLogout))
	mux.HandleFunc("/api/me", s.needAuth(s.handleMe))
	mux.HandleFunc("/api/me/password", s.needAuth(s.handleChangeOwnPassword))
	mux.HandleFunc("/api/tenants", s.needAuth(s.handleTenants))
	mux.HandleFunc("/api/tenants/", s.needAuth(s.handleTenantsItem))
	mux.HandleFunc("/api/users", s.needAuth(s.handleUsers))
	mux.HandleFunc("/api/admin-users", s.needAuth(s.handleAdminUsers))
	mux.HandleFunc("/api/admin-users/", s.needAuth(s.handleAdminUserItem))
	mux.HandleFunc("/api/audit", s.needAuth(s.handleAuditList))
	mux.HandleFunc("/api/dids", s.needAuth(s.handleDIDs))
	mux.HandleFunc("/api/dashboard", s.needAuth(s.handleGlobalDashboard))
	// Phase 2h — recording cross-tenant dashboard (superadmin).
	mux.HandleFunc("/api/recording-usage", s.needAuth(s.handleRecordingUsage))
	// Phase 2e handled inside handleTenantsItem subroutes:
	//   /api/tenants/:id/trunks(/...), /dialplan(/...), /limits,
	//   /outbound-rules
	// --- End-user portal ---
	mux.HandleFunc("/api/portal/login", s.handlePortalLogin)
	mux.HandleFunc("/api/portal/logout", s.needPortalAuth(s.handlePortalLogout))
	mux.HandleFunc("/api/portal/me", s.needPortalAuth(s.handlePortalMe))
	mux.HandleFunc("/api/portal/cdr", s.needPortalAuth(s.handlePortalCDR))
	mux.HandleFunc("/api/portal/password", s.needPortalAuth(s.handlePortalChangePassword))
	mux.HandleFunc("/api/portal/state", s.needPortalAuth(s.handlePortalState))
	mux.HandleFunc("/api/portal/directory", s.needPortalAuth(s.handlePortalDirectory))
	mux.HandleFunc("/api/portal/dids", s.needPortalAuth(s.handlePortalDIDs))
	// Phase 2h — portal: list / stream own-ext recordings.
	mux.HandleFunc("/api/portal/recordings", s.needPortalAuth(s.handlePortalRecordings))
	mux.HandleFunc("/api/portal/recordings/", s.needPortalAuth(s.handlePortalRecordingItem))
	// Phase 2i — VPN enrollment (public), system-wide status (superadmin),
	// and end-user self-service code request.
	mux.HandleFunc("/api/vpn/enroll", s.handleVPNEnroll)
	mux.HandleFunc("/api/vpn/status", s.needAuth(s.handleVPNStatus))
	mux.HandleFunc("/api/portal/vpn/code", s.needPortalAuth(s.handlePortalVPNCode))
	// Phase 2j - cross-tenant live calls (superadmin).
	mux.HandleFunc("/api/calls/live", s.needAuth(s.handleLiveCallsGlobal))

	addr := envDefault("LISTEN_ADDR", ":8088")
	log.Printf("tenant-admin-api listening on %s (dev=%v)", addr, s.devMode)
	go s.sessionSweeper(ctx)
	go s.usageRoller(ctx)
	s.ensureRecordingTree()
	go s.recordingTreeRepair(ctx)
	go s.recordingSweeper(ctx)
	go s.vpnHandshakeSweeper(ctx)
	if err := http.ListenAndServe(addr, logging(mux)); err != nil {
		log.Fatal(err)
	}
}

// ---------- helpers ----------

func envDefault(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func envBool(k string, d bool) bool {
	if v := os.Getenv(k); v != "" {
		return v == "1" || v == "true"
	}
	return d
}

func envDuration(k string, d time.Duration) time.Duration {
	if v := os.Getenv(k); v != "" {
		if x, err := time.ParseDuration(v); err == nil {
			return x
		}
	}
	return d
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func logging(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusRecorder{ResponseWriter: w, code: 200}
		h.ServeHTTP(sw, r)
		log.Printf("%s %s %d %s", r.Method, r.URL.Path, sw.code, time.Since(start).Truncate(time.Microsecond))
	})
}

type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (r *statusRecorder) WriteHeader(c int) { r.code = c; r.ResponseWriter.WriteHeader(c) }

// ---------- session + auth ----------

type session struct {
	ID       string
	UserID   int
	TenantID *int
	Role     string
	Username string
}

const sessionCookieName = "tadm_sid"

func (s *server) sessionFromReq(r *http.Request) (*session, error) {
	c, err := r.Cookie(sessionCookieName)
	if err != nil {
		return nil, err
	}
	var se session
	row := s.db.QueryRow(r.Context(), `
		SELECT ts.id::text, u.id, u.tenant_id, u.role, u.username
		FROM tenant_sessions ts
		JOIN tenant_users u ON u.id = ts.user_id
		WHERE ts.id = $1 AND ts.expires_at > now() AND u.enabled
	`, c.Value)
	if err := row.Scan(&se.ID, &se.UserID, &se.TenantID, &se.Role, &se.Username); err != nil {
		return nil, err
	}
	return &se, nil
}

type ctxKey int

const sessCtxKey ctxKey = 1

func sessionFromCtx(r *http.Request) *session {
	v, _ := r.Context().Value(sessCtxKey).(*session)
	return v
}

func (s *server) needAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		se, err := s.sessionFromReq(r)
		if err != nil || se == nil {
			writeErr(w, http.StatusUnauthorized, "not logged in")
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), sessCtxKey, se))
		next(w, r)
	}
}

// tenantScope is the single place that maps "what tenant_id should a query
// filter on" for the active session. superadmin may pass ?tenant_id=<N> to
// select; tenant_admin is always pinned to their own tenant_id.
func tenantScope(r *http.Request, se *session) (int, error) {
	if se.Role == "tenant_admin" && se.TenantID != nil {
		return *se.TenantID, nil
	}
	if se.Role == "superadmin" {
		if q := r.URL.Query().Get("tenant_id"); q != "" {
			n, err := strconv.Atoi(q)
			if err != nil {
				return 0, errors.New("bad tenant_id")
			}
			return n, nil
		}
	}
	return 0, nil // 0 = "all tenants" (superadmin without filter)
}

// ---------- handlers ----------

func (s *server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if err := s.db.Ping(r.Context()); err != nil {
		writeErr(w, http.StatusServiceUnavailable, "db: "+err.Error())
		return
	}
	writeJSON(w, 200, map[string]string{"ok": "1"})
}

type loginReq struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

func (s *server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	var in loginReq
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "bad json")
		return
	}
	ctx := r.Context()
	var (
		uid      int
		tid      *int
		role     string
		hash     string
		username string
		enabled  bool
	)
	var lockedUntil *time.Time
	err := s.db.QueryRow(ctx, `
		SELECT id, tenant_id, role, password_hash, username, enabled, locked_until
		FROM tenant_users WHERE lower(username) = lower($1)
	`, in.Username).Scan(&uid, &tid, &role, &hash, &username, &enabled, &lockedUntil)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			s.writeAudit(ctx, auditEntry{
				Action: "login.unknown_user", RemoteAddr: r.RemoteAddr,
				Detail: map[string]any{"username": in.Username},
			})
			writeErr(w, http.StatusUnauthorized, "bad credentials")
			return
		}
		writeErr(w, http.StatusInternalServerError, "db error")
		return
	}
	// 'user' (portal-shadow) rows must not reach the admin login path.
	if role == "user" {
		writeErr(w, http.StatusUnauthorized, "bad credentials")
		return
	}
	if !enabled {
		writeErr(w, http.StatusForbidden, "account disabled")
		return
	}
	if lockedUntil != nil && lockedUntil.After(time.Now()) {
		s.writeAudit(ctx, auditEntry{
			ActorUserID: &uid, ActorName: username, ActorRole: role, TenantID: tid,
			Action: "login.locked", RemoteAddr: r.RemoteAddr,
		})
		writeErr(w, http.StatusTooManyRequests, "account locked")
		return
	}
	if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(in.Password)); err != nil {
		s.recordLoginFailure(ctx, uid)
		s.writeAudit(ctx, auditEntry{
			ActorUserID: &uid, ActorName: username, ActorRole: role, TenantID: tid,
			Action: "login.fail", RemoteAddr: r.RemoteAddr,
		})
		writeErr(w, http.StatusUnauthorized, "bad credentials")
		return
	}
	s.clearLoginFailure(ctx, uid)
	// For a tenant_admin, double-check the parent tenant is still active.
	if tid != nil {
		var status string
		if err := s.db.QueryRow(ctx, `SELECT status FROM tenants WHERE id = $1`, *tid).Scan(&status); err != nil {
			writeErr(w, http.StatusInternalServerError, "db error")
			return
		}
		if status != "active" {
			writeErr(w, http.StatusForbidden, "tenant "+status)
			return
		}
	}
	// Mint a session.
	var sid string
	err = s.db.QueryRow(ctx, `
		INSERT INTO tenant_sessions (user_id, expires_at, remote_addr, user_agent)
		VALUES ($1, now() + $2::interval, $3, $4)
		RETURNING id::text
	`, uid, s.sessionTTL.String(), r.RemoteAddr, r.UserAgent()).Scan(&sid)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "db error")
		return
	}
	_, _ = s.db.Exec(ctx, `UPDATE tenant_users SET last_login_at = now() WHERE id = $1`, uid)
	s.writeAudit(ctx, auditEntry{
		ActorUserID: &uid, ActorName: username, ActorRole: role, TenantID: tid,
		Action: "login.success", RemoteAddr: r.RemoteAddr,
	})

	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    sid,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   !s.devMode,
		Expires:  time.Now().Add(s.sessionTTL),
	})
	writeJSON(w, 200, map[string]any{
		"username": username, "role": role, "tenant_id": tid,
	})
}

func (s *server) handleLogout(w http.ResponseWriter, r *http.Request) {
	se := sessionFromCtx(r)
	if se != nil {
		_, _ = s.db.Exec(r.Context(), `DELETE FROM tenant_sessions WHERE id = $1`, se.ID)
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		MaxAge:   -1,
	})
	writeJSON(w, 200, map[string]string{"ok": "1"})
}

func (s *server) handleMe(w http.ResponseWriter, r *http.Request) {
	se := sessionFromCtx(r)
	// These headers let nginx's auth_request copy the identity onto the
	// request it forwards to Grafana. We also look up the tenant slug when the
	// session is scoped to one tenant so Grafana row-filters cleanly.
	slug := ""
	if se.TenantID != nil {
		_ = s.db.QueryRow(r.Context(), `SELECT slug FROM tenants WHERE id = $1`, *se.TenantID).Scan(&slug)
	}
	w.Header().Set("X-Auth-User", se.Username)
	w.Header().Set("X-Auth-Role", se.Role)
	w.Header().Set("X-Auth-Tenant", slug)
	writeJSON(w, 200, map[string]any{
		"username":    se.Username,
		"role":        se.Role,
		"tenant_id":   se.TenantID,
		"tenant_slug": slug,
	})
}

// ---------- tenants ----------

type tenantRow struct {
	ID                 int      `json:"id"`
	Slug               string   `json:"slug"`
	Name               string   `json:"name"`
	Status             string   `json:"status"`
	PlanMinutesQuota   int      `json:"plan_minutes_quota"`
	PlanCallsMax       int      `json:"plan_calls_max"`
	PlanExtensionsMax  int      `json:"plan_extensions_max"`
	ConcurrentMax      int      `json:"concurrent_max"`
	WebhookURL         *string  `json:"webhook_url"`
	WebhookSecret      *string  `json:"webhook_secret,omitempty"`
	WebhookEvents      []string `json:"webhook_events"`
	MinutesUsedToday   float64  `json:"minutes_used_today"`
	CallsToday         int      `json:"calls_today"`
	ConcurrentNow      int      `json:"concurrent_now"`
	ExtensionsCount    int      `json:"extensions_count"`
	// Phase 2h additions. Nil-safe (always set by DEFAULT in schema).
	RecordingEnabled       bool   `json:"recording_enabled"`
	RecordingQuotaBytes    int64  `json:"recording_quota_bytes"`
	RecordingRetentionDays int    `json:"recording_retention_days"`
	RecordingOverflow      string `json:"recording_overflow"`
	CDRRetentionDays       int    `json:"cdr_retention_days"`
	// Phase 2i additions.
	RequireTLS             bool   `json:"require_tls"`
	VPNPeersMax            int    `json:"vpn_peers_max"`
	VPNActivePeers         int    `json:"vpn_active_peers"`
	// Phase 2j additions.
	MonitoringEnabled      bool   `json:"monitoring_enabled"`
	MonitorConcurrentMax   int    `json:"monitor_concurrent_max"`
}

func (s *server) handleTenants(w http.ResponseWriter, r *http.Request) {
	se := sessionFromCtx(r)
	switch r.Method {
	case http.MethodGet:
		s.listTenants(w, r, se)
	case http.MethodPost:
		if se.Role != "superadmin" {
			writeErr(w, http.StatusForbidden, "superadmin only")
			return
		}
		s.createTenant(w, r)
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method")
	}
}

func (s *server) listTenants(w http.ResponseWriter, r *http.Request, se *session) {
	ctx := r.Context()
	var rows pgx.Rows
	var err error
	if se.Role == "superadmin" {
		rows, err = s.db.Query(ctx, tenantListQuery)
	} else {
		rows, err = s.db.Query(ctx, tenantListQuery+" WHERE t.id = $1", *se.TenantID)
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()
	out := []tenantRow{}
	for rows.Next() {
		var t tenantRow
		var secret *string
		if err := rows.Scan(&t.ID, &t.Slug, &t.Name, &t.Status,
			&t.PlanMinutesQuota, &t.PlanCallsMax, &t.PlanExtensionsMax, &t.ConcurrentMax,
			&t.WebhookURL, &secret, &t.WebhookEvents,
			&t.MinutesUsedToday, &t.CallsToday, &t.ConcurrentNow, &t.ExtensionsCount,
			&t.RecordingEnabled, &t.RecordingQuotaBytes,
			&t.RecordingRetentionDays, &t.RecordingOverflow,
			&t.CDRRetentionDays,
			&t.RequireTLS, &t.VPNPeersMax, &t.VPNActivePeers,
			&t.MonitoringEnabled, &t.MonitorConcurrentMax); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		// Never ship the webhook secret in bulk listings; only on the per-tenant GET
		// and only for a user who's allowed to see this tenant.
		t.WebhookSecret = nil
		_ = secret
		out = append(out, t)
	}
	writeJSON(w, 200, out)
}

const tenantListQuery = `
	SELECT t.id, t.slug, t.name, t.status,
	       t.plan_minutes_quota, t.plan_calls_max,
	       t.plan_extensions_max, t.concurrent_max,
	       t.webhook_url, t.webhook_secret, t.webhook_events,
	       COALESCE(m.minutes_today, 0)::float8,
	       COALESCE(m.calls_today, 0)::int,
	       COALESCE(m.calls_in_flight_estimate, 0)::int,
	       (SELECT count(*)::int FROM directory_domain_users du
	          JOIN directory_domains d ON d.id = du.parent_id
	          WHERE d.tenant_id = t.id),
	       t.recording_enabled, t.recording_quota_bytes,
	       t.recording_retention_days, t.recording_overflow,
	       t.cdr_retention_days,
	       t.require_tls, t.vpn_peers_max,
	       (SELECT count(*)::int FROM vpn_peers WHERE tenant_id = t.id AND revoked_at IS NULL),
	       t.monitoring_enabled, t.monitor_concurrent_max
	FROM tenants t
	LEFT JOIN tenant_call_metrics m ON m.id = t.id
`

type tenantCreateReq struct {
	Slug               string   `json:"slug"`
	Name               string   `json:"name"`
	Status             string   `json:"status"`
	PlanMinutesQuota   int      `json:"plan_minutes_quota"`
	PlanCallsMax       int      `json:"plan_calls_max"`
	PlanExtensionsMax  int      `json:"plan_extensions_max"`
	ConcurrentMax      int      `json:"concurrent_max"`
	WebhookURL         string   `json:"webhook_url"`
	WebhookSecret      string   `json:"webhook_secret"`
	WebhookEvents      []string `json:"webhook_events"`
}


// FS internal profile needs the `dial-string` parameter on every
// directory_domain, or originate/bridge to user/<ext>@<domain> fails with
// MANDATORY_IE_MISSING. Mirror the td1.tekomi.vn production value exactly.
const dialStringValue = "{sip_invite_domain=${dialed_domain},presence_id=${dialed_user}@${dialed_domain}}${sofia_contact(internal/${dialed_user}@${dialed_domain})}"

// ensureDialStringForAllDomains inserts the dial-string parameter for any
// directory_domain that is missing it. Safe to call at startup and after
// a tenant create. Uses ON CONFLICT so a repeat is a no-op.
func (s *server) ensureDialStringForAllDomains(ctx context.Context) {
	rows, err := s.db.Query(ctx, `
		SELECT d.id FROM directory_domains d
		WHERE NOT EXISTS (
		  SELECT 1 FROM directory_domain_parameters p
		  WHERE p.parent_id = d.id AND p.name = 'dial-string'
		)`)
	if err != nil {
		log.Printf("ensureDialStringForAllDomains query: %v", err)
		return
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		_, err := s.db.Exec(ctx, `
			INSERT INTO directory_domain_parameters
			    (parent_id, position, enabled, name, value, description)
			VALUES ($1, 1, TRUE, 'dial-string', $2, '')
			ON CONFLICT DO NOTHING`, id, dialStringValue)
		if err != nil {
			log.Printf("ensureDialStringForAllDomains insert dom=%d: %v", id, err)
			continue
		}
		log.Printf("ensureDialStringForAllDomains: added dial-string to directory_domains id=%d", id)
	}
}

func (s *server) createTenant(w http.ResponseWriter, r *http.Request) {
	var in tenantCreateReq
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "bad json")
		return
	}
	if in.Slug == "" || in.Name == "" {
		writeErr(w, http.StatusBadRequest, "slug and name required")
		return
	}
	if len(in.WebhookEvents) == 0 {
		in.WebhookEvents = []string{"call.*"}
	}
	var id int
	err := s.db.QueryRow(r.Context(), `
		INSERT INTO tenants (slug, name, status, plan_minutes_quota, plan_calls_max,
		                     plan_extensions_max, concurrent_max,
		                     webhook_url, webhook_secret, webhook_events)
		VALUES ($1, $2, 'active', $3, $4, $5, $6, NULLIF($7,''), NULLIF($8,''), $9)
		RETURNING id
	`, in.Slug, in.Name,
		in.PlanMinutesQuota, in.PlanCallsMax, in.PlanExtensionsMax, in.ConcurrentMax,
		in.WebhookURL, in.WebhookSecret, in.WebhookEvents).Scan(&id)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	_ = s.ensureTenantRecordingDir(id)
	s.ensureDialStringForAllDomains(r.Context())
	writeJSON(w, 201, map[string]any{"id": id, "slug": in.Slug})
}

// /api/tenants/:id         GET, PUT, DELETE
// /api/tenants/:id/cdr     GET
// /api/tenants/:id/webhook GET, PUT
// /api/tenants/:id/webhook/test POST
// /api/tenants/:id/webhook/log  GET
// /api/tenants/:id/extensions   GET
// /api/tenants/:id/dids         GET, POST
func (s *server) handleTenantsItem(w http.ResponseWriter, r *http.Request) {
	se := sessionFromCtx(r)
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/tenants/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		writeErr(w, http.StatusNotFound, "missing tenant id")
		return
	}
	tenantID, err := strconv.Atoi(parts[0])
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad tenant id")
		return
	}
	// RBAC: tenant_admin can only touch their own tenant.
	if se.Role == "tenant_admin" && (se.TenantID == nil || *se.TenantID != tenantID) {
		writeErr(w, http.StatusForbidden, "forbidden")
		return
	}
	sub := ""
	if len(parts) > 1 {
		sub = parts[1]
	}
	switch sub {
	case "":
		s.tenantItem(w, r, tenantID, se)
	case "cdr":
		s.tenantCDR(w, r, tenantID)
	case "extensions":
		s.tenantExtensionsCRUD(w, r, tenantID, se, parts[2:])
	case "dids":
		if len(parts) > 2 {
			didID, err := strconv.Atoi(parts[2])
			if err != nil {
				writeErr(w, http.StatusBadRequest, "bad did id")
				return
			}
			if len(parts) > 3 && parts[3] == "assign" {
				if !roleAllowsWrite(se.Role) {
					writeErr(w, http.StatusForbidden, "forbidden")
					return
				}
				s.assignDIDInbound(w, r, se, tenantID, didID)
				return
			}
			writeErr(w, http.StatusNotFound, "unknown did subresource")
			return
		}
		s.tenantDIDs(w, r, tenantID, se)
	case "usage":
		s.tenantUsage(w, r, tenantID)
	case "dashboard":
		s.tenantDashboard(w, r, tenantID, false)
	case "trunks":
		// /trunks/status is a convenience subroute right under /trunks
		// so the SPA doesn't need a separate base path.
		if len(parts) > 2 && parts[2] == "status" {
			s.tenantTrunkStatus(w, r, tenantID, se)
			return
		}
		s.tenantTrunksCRUD(w, r, tenantID, se, parts[2:])
	case "media":
		s.handleMedia(w, r, tenantID, se, parts[2:])
	case "recordings":
		s.handleRecordings(w, r, tenantID, se, parts[2:])
	case "recording-settings":
		s.handleRecordingSettings(w, r, tenantID, se)
	case "vpn":
		s.handleTenantVPN(w, r, tenantID, se, parts[2:])
	case "vpn-settings":
		s.handleVPNSettings(w, r, tenantID, se)
	case "calls":
		if len(parts) > 2 && parts[2] == "live" {
			s.handleLiveCalls(w, r, tenantID, se)
			return
		}
		if len(parts) > 3 {
			switch parts[3] {
			case "monitor":
				s.handleMonitorAction(w, r, tenantID, se, parts[2])
				return
			case "hangup":
				s.handleHangupCall(w, r, tenantID, se, parts[2])
				return
			}
		}
		writeErr(w, http.StatusNotFound, "unknown call subroute")
	case "monitor-settings":
		s.handleMonitorSettings(w, r, tenantID, se)
	case "registrations-insecure":
		s.handleInsecureRegistrations(w, r, tenantID, se)
	case "dialplan":
		s.handleTemplates(w, r, tenantID, se, parts[2:])
	case "limits":
		s.handleTenantLimits(w, r, tenantID, se)
	case "outbound-rules":
		s.handleOutboundRules(w, r, tenantID, se)
	case "webhook":
		if len(parts) > 2 && parts[2] == "test" {
			s.tenantWebhookTest(w, r, tenantID)
			return
		}
		if len(parts) > 2 && parts[2] == "log" {
			s.tenantWebhookLog(w, r, tenantID)
			return
		}
		s.tenantWebhook(w, r, tenantID, se)
	default:
		writeErr(w, http.StatusNotFound, "unknown subresource")
	}
}

func (s *server) tenantItem(w http.ResponseWriter, r *http.Request, id int, se *session) {
	ctx := r.Context()
	switch r.Method {
	case http.MethodGet:
		row := s.db.QueryRow(ctx, tenantListQuery+" WHERE t.id = $1", id)
		var t tenantRow
		var secret *string
		if err := row.Scan(&t.ID, &t.Slug, &t.Name, &t.Status,
			&t.PlanMinutesQuota, &t.PlanCallsMax, &t.PlanExtensionsMax, &t.ConcurrentMax,
			&t.WebhookURL, &secret, &t.WebhookEvents,
			&t.MinutesUsedToday, &t.CallsToday, &t.ConcurrentNow, &t.ExtensionsCount,
			&t.RecordingEnabled, &t.RecordingQuotaBytes,
			&t.RecordingRetentionDays, &t.RecordingOverflow,
			&t.CDRRetentionDays,
			&t.RequireTLS, &t.VPNPeersMax, &t.VPNActivePeers,
			&t.MonitoringEnabled, &t.MonitorConcurrentMax); err != nil {
			writeErr(w, http.StatusNotFound, "not found")
			return
		}
		t.WebhookSecret = secret // detail view shows the secret to anyone with access.
		writeJSON(w, 200, t)
	case http.MethodPut:
		if se.Role != "superadmin" {
			writeErr(w, http.StatusForbidden, "superadmin only for tenant fields")
			return
		}
		var in tenantCreateReq
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeErr(w, http.StatusBadRequest, "bad json")
			return
		}
		_, err := s.db.Exec(ctx, `
			UPDATE tenants SET name = COALESCE(NULLIF($2,''), name),
			  status = COALESCE(NULLIF($7,''), status),
			  plan_minutes_quota = $3, plan_calls_max = $4,
			  plan_extensions_max = $5, concurrent_max = $6
			WHERE id = $1
		`, id, in.Name, in.PlanMinutesQuota, in.PlanCallsMax, in.PlanExtensionsMax, in.ConcurrentMax, in.Status)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		s.auditFromSession(r, se, "tenant.update", "tenant", strconv.Itoa(id),
			map[string]any{"status": in.Status})
		writeJSON(w, 200, map[string]string{"ok": "1"})
	case http.MethodDelete:
		if se.Role != "superadmin" {
			writeErr(w, http.StatusForbidden, "superadmin only")
			return
		}
		// Archive instead of hard-delete so CDR history stays attached.
		_, err := s.db.Exec(ctx, `UPDATE tenants SET status='archived' WHERE id=$1 AND slug <> 'default'`, id)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, 200, map[string]string{"ok": "1"})
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method")
	}
}

func (s *server) tenantCDR(w http.ResponseWriter, r *http.Request, id int) {
	rows, err := s.db.Query(r.Context(), `
		SELECT uuid::text,
		       EXTRACT(EPOCH FROM start_stamp)::BIGINT,
		       COALESCE(EXTRACT(EPOCH FROM answer_stamp), 0)::BIGINT,
		       EXTRACT(EPOCH FROM end_stamp)::BIGINT,
		       duration, billsec,
		       caller_id_number, caller_id_name, destination_number,
		       cdr_direction_of(destination_number), hangup_cause
		FROM cdr WHERE tenant_id = $1
		ORDER BY start_stamp DESC LIMIT 200
	`, id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var uuid, dir, hc string
		var startS, answerS, endS int64
		var dur, bill int
		var cidN, cidName, dest *string
		if err := rows.Scan(&uuid, &startS, &answerS, &endS, &dur, &bill,
			&cidN, &cidName, &dest, &dir, &hc); err != nil {
			continue
		}
		out = append(out, map[string]any{
			"uuid":        uuid,
			"start":       startS,
			"answer":      answerS,
			"end":         endS,
			"duration":    dur,
			"billsec":     bill,
			"caller_num":  cidN,
			"caller_name": cidName,
			"destination": dest,
			"direction":   dir,
			"hangup":      hc,
		})
	}
	writeJSON(w, 200, out)
}

func (s *server) tenantExtensions(w http.ResponseWriter, r *http.Request, id int) {
	rows, err := s.db.Query(r.Context(), `
		SELECT du.name, d.name, du.enabled, du.description
		FROM directory_domain_users du
		JOIN directory_domains d ON d.id = du.parent_id
		WHERE d.tenant_id = $1
		ORDER BY d.name, du.name
	`, id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var ext, domain, desc string
		var enabled bool
		if err := rows.Scan(&ext, &domain, &enabled, &desc); err != nil {
			continue
		}
		out = append(out, map[string]any{
			"ext": ext, "domain": domain, "enabled": enabled, "description": desc,
		})
	}
	writeJSON(w, 200, out)
}

type didReq struct {
	Number      string `json:"number"`
	Direction   string `json:"direction"`
	Description string `json:"description"`
}

func (s *server) tenantDIDs(w http.ResponseWriter, r *http.Request, id int, se *session) {
	ctx := r.Context()
	switch r.Method {
	case http.MethodGet:
		rows, err := s.db.Query(ctx, `
			SELECT id, number, direction, description, enabled, created_at
			FROM tenant_dids WHERE tenant_id = $1 ORDER BY number
		`, id)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		defer rows.Close()
		out := []map[string]any{}
		for rows.Next() {
			var did struct {
				ID          int       `json:"id"`
				Number      string    `json:"number"`
				Direction   string    `json:"direction"`
				Description *string   `json:"description"`
				Enabled     bool      `json:"enabled"`
				CreatedAt   time.Time `json:"created_at"`
			}
			if err := rows.Scan(&did.ID, &did.Number, &did.Direction, &did.Description, &did.Enabled, &did.CreatedAt); err != nil {
				continue
			}
			out = append(out, map[string]any{
				"id": did.ID, "number": did.Number, "direction": did.Direction,
				"description": did.Description, "enabled": did.Enabled, "created_at": did.CreatedAt,
			})
		}
		writeJSON(w, 200, out)
	case http.MethodPost:
		if se.Role != "superadmin" {
			writeErr(w, http.StatusForbidden, "superadmin only")
			return
		}
		var in didReq
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeErr(w, http.StatusBadRequest, "bad json")
			return
		}
		if in.Direction == "" {
			in.Direction = "both"
		}
		_, err := s.db.Exec(ctx, `
			INSERT INTO tenant_dids (tenant_id, number, direction, description)
			VALUES ($1, $2, $3, NULLIF($4, ''))
		`, id, in.Number, in.Direction, in.Description)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, 201, map[string]string{"ok": "1"})
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method")
	}
}

func (s *server) tenantUsage(w http.ResponseWriter, r *http.Request, id int) {
	days, _ := strconv.Atoi(r.URL.Query().Get("days"))
	if days <= 0 || days > 365 {
		days = 30
	}
	rows, err := s.db.Query(r.Context(), `
		SELECT bucket_day, calls_total, calls_inbound, calls_outbound,
		       calls_answered, minutes_total, minutes_billable
		FROM tenant_usage_daily
		WHERE tenant_id = $1 AND bucket_day >= CURRENT_DATE - $2::int
		ORDER BY bucket_day DESC
	`, id, days)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var day time.Time
		var callsTot, callsIn, callsOut, callsAns int
		var minTot, minBill float64
		if err := rows.Scan(&day, &callsTot, &callsIn, &callsOut, &callsAns, &minTot, &minBill); err != nil {
			continue
		}
		out = append(out, map[string]any{
			"day":              day.Format("2006-01-02"),
			"calls_total":      callsTot,
			"calls_inbound":    callsIn,
			"calls_outbound":   callsOut,
			"calls_answered":   callsAns,
			"minutes_total":    minTot,
			"minutes_billable": minBill,
		})
	}
	writeJSON(w, 200, out)
}

type webhookReq struct {
	URL    string   `json:"webhook_url"`
	Secret string   `json:"webhook_secret"`
	Events []string `json:"webhook_events"`
}

func (s *server) tenantWebhook(w http.ResponseWriter, r *http.Request, id int, se *session) {
	ctx := r.Context()
	switch r.Method {
	case http.MethodGet:
		var url, secret *string
		var events []string
		err := s.db.QueryRow(ctx, `
			SELECT webhook_url, webhook_secret, webhook_events FROM tenants WHERE id=$1
		`, id).Scan(&url, &secret, &events)
		if err != nil {
			writeErr(w, http.StatusNotFound, "not found")
			return
		}
		writeJSON(w, 200, map[string]any{
			"webhook_url": url, "webhook_secret": secret, "webhook_events": events,
		})
	case http.MethodPut:
		var in webhookReq
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeErr(w, http.StatusBadRequest, "bad json")
			return
		}
		if len(in.Events) == 0 {
			in.Events = []string{"call.*"}
		}
		_, err := s.db.Exec(ctx, `
			UPDATE tenants
			SET webhook_url = NULLIF($2, ''),
			    webhook_secret = NULLIF($3, ''),
			    webhook_events = $4
			WHERE id = $1
		`, id, in.URL, in.Secret, in.Events)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		_ = se
		writeJSON(w, 200, map[string]string{"ok": "1"})
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method")
	}
}

func (s *server) tenantWebhookTest(w http.ResponseWriter, r *http.Request, id int) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	// Synthesize a `webhook.test` NOTIFY so the sidecar dispatcher
	// treats the delivery exactly like a real one — same signing, same log,
	// same retry policy. Payload identifies itself as a test so the receiver
	// can discard it safely.
	_, err := s.db.Exec(r.Context(), `
		SELECT pg_notify('webhook', json_build_object(
			'event', 'webhook.test',
			'tenant_id', $1::int,
			'issued_at', (EXTRACT(EPOCH FROM now())*1000)::bigint,
			'note', 'triggered by tenant-admin-api'
		)::text)
	`, id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, 202, map[string]string{"status": "queued"})
}

func (s *server) tenantWebhookLog(w http.ResponseWriter, r *http.Request, id int) {
	rows, err := s.db.Query(r.Context(), `
		SELECT id, event, attempt, status_code, response_body,
		       created_at, delivered_at, next_retry_at, error,
		       CASE WHEN delivered_at IS NOT NULL THEN 'delivered'
		            WHEN next_retry_at IS NOT NULL THEN 'retry'
		            WHEN error IS NOT NULL THEN 'error'
		            ELSE 'pending' END
		FROM webhook_delivery_log
		WHERE tenant_id = $1
		ORDER BY id DESC LIMIT 100
	`, id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var row struct {
			ID         int64
			Event      string
			Attempt    int
			RespCode   *int
			RespBody   *string
			Created    time.Time
			Delivered  *time.Time
			NextRetry  *time.Time
			ErrorMsg   *string
			Status     string
		}
		if err := rows.Scan(&row.ID, &row.Event, &row.Attempt,
			&row.RespCode, &row.RespBody, &row.Created, &row.Delivered,
			&row.NextRetry, &row.ErrorMsg, &row.Status); err != nil {
			continue
		}
		out = append(out, map[string]any{
			"id": row.ID, "event": row.Event, "status": row.Status,
			"attempt": row.Attempt, "response_code": row.RespCode,
			"response_body": row.RespBody, "created_at": row.Created,
			"delivered_at": row.Delivered, "next_retry_at": row.NextRetry,
			"error": row.ErrorMsg,
		})
	}
	writeJSON(w, 200, out)
}

// ---------- users ----------

type userCreateReq struct {
	Username    string `json:"username"`
	Password    string `json:"password"`
	Role        string `json:"role"`
	TenantID    *int   `json:"tenant_id"`
	DisplayName string `json:"display_name"`
}

func (s *server) handleUsers(w http.ResponseWriter, r *http.Request) {
	se := sessionFromCtx(r)
	if se.Role != "superadmin" {
		writeErr(w, http.StatusForbidden, "superadmin only")
		return
	}
	ctx := r.Context()
	switch r.Method {
	case http.MethodGet:
		rows, err := s.db.Query(ctx, `
			SELECT id, username, role, tenant_id, display_name, enabled, last_login_at, created_at
			FROM tenant_users ORDER BY username
		`)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		defer rows.Close()
		out := []map[string]any{}
		for rows.Next() {
			var id int
			var uname, role string
			var tid *int
			var disp *string
			var enabled bool
			var last *time.Time
			var created time.Time
			if err := rows.Scan(&id, &uname, &role, &tid, &disp, &enabled, &last, &created); err != nil {
				continue
			}
			out = append(out, map[string]any{
				"id": id, "username": uname, "role": role, "tenant_id": tid,
				"display_name": disp, "enabled": enabled,
				"last_login_at": last, "created_at": created,
			})
		}
		writeJSON(w, 200, out)
	case http.MethodPost:
		var in userCreateReq
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeErr(w, http.StatusBadRequest, "bad json")
			return
		}
		if in.Username == "" || in.Password == "" || in.Role == "" {
			writeErr(w, http.StatusBadRequest, "username, password, role required")
			return
		}
		if in.Role != "superadmin" && in.Role != "tenant_admin" {
			writeErr(w, http.StatusBadRequest, "role must be superadmin|tenant_admin")
			return
		}
		if in.Role == "tenant_admin" && in.TenantID == nil {
			writeErr(w, http.StatusBadRequest, "tenant_admin needs tenant_id")
			return
		}
		if in.Role == "superadmin" && in.TenantID != nil {
			writeErr(w, http.StatusBadRequest, "superadmin has no tenant_id")
			return
		}
		hash, err := bcrypt.GenerateFromPassword([]byte(in.Password), 12)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "bcrypt")
			return
		}
		var id int
		err = s.db.QueryRow(ctx, `
			INSERT INTO tenant_users (username, password_hash, role, tenant_id, display_name)
			VALUES ($1, $2, $3, $4, NULLIF($5, '')) RETURNING id
		`, in.Username, string(hash), in.Role, in.TenantID, in.DisplayName).Scan(&id)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, 201, map[string]any{"id": id})
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method")
	}
}

// Return DIDs across all tenants (for the superadmin DID page), or own tenant's.
func (s *server) handleDIDs(w http.ResponseWriter, r *http.Request) {
	se := sessionFromCtx(r)
	ctx := r.Context()
	var rows pgx.Rows
	var err error
	if se.Role == "superadmin" {
		rows, err = s.db.Query(ctx, `
			SELECT d.id, d.number, d.direction, d.description, d.enabled, d.tenant_id, t.slug
			FROM tenant_dids d JOIN tenants t ON t.id = d.tenant_id
			ORDER BY d.number
		`)
	} else {
		rows, err = s.db.Query(ctx, `
			SELECT d.id, d.number, d.direction, d.description, d.enabled, d.tenant_id, t.slug
			FROM tenant_dids d JOIN tenants t ON t.id = d.tenant_id
			WHERE d.tenant_id = $1
			ORDER BY d.number
		`, *se.TenantID)
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, tid int
		var number, direction, slug string
		var desc *string
		var enabled bool
		if err := rows.Scan(&id, &number, &direction, &desc, &enabled, &tid, &slug); err != nil {
			continue
		}
		out = append(out, map[string]any{
			"id": id, "number": number, "direction": direction,
			"description": desc, "enabled": enabled,
			"tenant_id": tid, "tenant_slug": slug,
		})
	}
	writeJSON(w, 200, out)
}

// ---------- background workers ----------

func (s *server) sessionSweeper(ctx context.Context) {
	t := time.NewTicker(10 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			_, err := s.db.Exec(ctx, `DELETE FROM tenant_sessions WHERE expires_at < now()`)
			if err != nil {
				log.Printf("session sweep: %v", err)
			}
		}
	}
}

func (s *server) usageRoller(ctx context.Context) {
	t := time.NewTicker(5 * time.Minute)
	defer t.Stop()
	for {
		roll := func() {
			rows, err := s.db.Query(ctx, `SELECT id FROM tenants WHERE status = 'active'`)
			if err != nil {
				log.Printf("usage roll query: %v", err)
				return
			}
			defer rows.Close()
			var ids []int
			for rows.Next() {
				var id int
				_ = rows.Scan(&id)
				ids = append(ids, id)
			}
			today := time.Now().UTC().Truncate(24 * time.Hour)
			for _, id := range ids {
				if _, err := s.db.Exec(ctx, `SELECT tenant_usage_rollup($1, $2)`, id, today); err != nil {
					log.Printf("usage rollup tenant=%d: %v", id, err)
				}
				if _, err := s.db.Exec(ctx, `SELECT tenant_usage_hangup_rollup($1, $2)`, id, today); err != nil {
					log.Printf("hangup rollup tenant=%d: %v", id, err)
				}
			}
		}
		roll()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// On first boot, if no superadmin exists and INITIAL_SUPERADMIN_PASSWORD is
// set, seed one superadmin (username `superadmin`). This is the only way the
// service ever writes a password it wasn't handed by an API caller; it runs
// at most once per deployment and then logs that the operator should rotate.
func (s *server) ensureBootstrapAdmin(ctx context.Context) error {
	var n int
	if err := s.db.QueryRow(ctx, `SELECT COUNT(*) FROM tenant_users WHERE role = 'superadmin'`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	pw := os.Getenv("INITIAL_SUPERADMIN_PASSWORD")
	if pw == "" {
		log.Printf("no superadmin yet and INITIAL_SUPERADMIN_PASSWORD not set; refusing to auto-create. Set the env var once, restart.")
		return nil
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(pw), 12)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `
		INSERT INTO tenant_users (username, password_hash, role, display_name, enabled)
		VALUES ('superadmin', $1, 'superadmin', 'Boot superadmin', true)
		ON CONFLICT (username) DO NOTHING
	`, string(hash))
	if err != nil {
		return err
	}
	log.Printf("bootstrap: created superadmin/'superadmin' from INITIAL_SUPERADMIN_PASSWORD; ROTATE and remove the env var before next start")
	return nil
}

// Keep the compiler from stripping these if we ever remove the last call.
var _ = hex.EncodeToString
var _ = fmt.Sprintf

// Global (superadmin-only) dashboard.
func (s *server) handleGlobalDashboard(w http.ResponseWriter, r *http.Request) {
	se := sessionFromCtx(r)
	if se.Role != "superadmin" {
		writeErr(w, http.StatusForbidden, "superadmin only")
		return
	}
	s.tenantDashboard(w, r, 0, true)
}
