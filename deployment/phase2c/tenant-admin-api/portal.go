package main

// End-user portal: SIP-ext-authenticated access.
//
// The portal lets a tenant's staff view their own CDR, change their SIP
// password, flip DND / call-forward, pick a preferred outbound DID, and read
// an internal directory. No stand-alone "portal password" exists — the
// portal verifies against the SIP password custompbx already stores in
// directory_domain_user_parameters.name='password'. Treating that value as
// plaintext is correct for SIP (the UA digest-authenticates against it);
// we just read it with pgcrypto-safe constant-time compare.
//
// Sessions live in the same tenant_sessions table as admin sessions, with a
// dedicated role 'user' in tenant_users — but 'user' rows are MINTED from
// the ext each login, not kept pre-provisioned.
//
// Security notes:
//  - Portal lockout is kept separately in ext_portal_state (not on
//    tenant_users) because an ext has no "user row" until it logs in once,
//    and we want lockout to persist even if an admin cycles the shadow user.
//  - must_change_password=true forces a redirect to the change-password
//    form on login; we seeded that true when the stored password is '1234',
//    '0000' or equals the ext name.
//  - Changing the SIP password rewrites directory_domain_user_parameters
//    AND invalidates every open user session for this ext. The device
//    itself has to re-register with the new credentials — the portal
//    response spells that out so the user doesn't just stare at a dead
//    phone afterwards.
//  - DND / CFWD / preferred outbound CLI are stored in ext_portal_state. A
//    dialplan guard will read them (06_quota_guard already has a slot to
//    chain through). No persistence outside custompbx DB.

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/bcrypt"
)

const (
	maxPortalAttempts = 5
	portalLockout     = 15 * time.Minute
	portalCookieName  = "tadm_portal_sid"
)

type portalSession struct {
	ID       string
	UserID   int    // tenant_users row (role='user')
	ExtID    int
	ExtName  string
	Domain   string
	TenantID int
}

// portalSessionFromReq returns the portal session, if any.
func (s *server) portalSessionFromReq(r *http.Request) (*portalSession, error) {
	c, err := r.Cookie(portalCookieName)
	if err != nil {
		return nil, err
	}
	var ps portalSession
	var disp *string
	err = s.db.QueryRow(r.Context(), `
		SELECT ts.id::text, u.id, u.display_name
		FROM tenant_sessions ts
		JOIN tenant_users u ON u.id = ts.user_id
		WHERE ts.id = $1 AND ts.expires_at > now()
		  AND u.enabled AND u.role = 'user'
	`, c.Value).Scan(&ps.ID, &ps.UserID, &disp)
	if err != nil {
		return nil, err
	}
	// display_name carries "ext_id|ext_name|domain|tenant_id" — the portal
	// has no separate join table today, so we encode the pointer back to
	// the directory row there. Harmless if an operator inspects it.
	if disp == nil {
		return nil, errors.New("no ext pointer in user row")
	}
	parts := strings.SplitN(*disp, "|", 4)
	if len(parts) != 4 {
		return nil, errors.New("bad ext pointer")
	}
	ps.ExtID, _ = strconv.Atoi(parts[0])
	ps.ExtName = parts[1]
	ps.Domain = parts[2]
	ps.TenantID, _ = strconv.Atoi(parts[3])
	return &ps, nil
}

func (s *server) needPortalAuth(next func(http.ResponseWriter, *http.Request, *portalSession)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ps, err := s.portalSessionFromReq(r)
		if err != nil || ps == nil {
			writeErr(w, http.StatusUnauthorized, "not logged in")
			return
		}
		next(w, r, ps)
	}
}

// POST /api/portal/login  {ext: "1099", domain: "td1.tekomi.vn", password: "..."}
type portalLoginReq struct {
	Ext      string `json:"ext"`
	Domain   string `json:"domain"`
	Password string `json:"password"`
}

func (s *server) handlePortalLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	var in portalLoginReq
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "bad json")
		return
	}
	// Allow "ext@domain" in a single field too.
	if in.Domain == "" && strings.Contains(in.Ext, "@") {
		parts := strings.SplitN(in.Ext, "@", 2)
		in.Ext, in.Domain = parts[0], parts[1]
	}
	if in.Ext == "" || in.Domain == "" || in.Password == "" {
		writeErr(w, http.StatusBadRequest, "ext/domain/password required")
		return
	}
	ctx := r.Context()
	// Look up ext + SIP password + tenant status.
	var extID, tenantID, domainID int
	var sipPwd *string
	var enabled bool
	err := s.db.QueryRow(ctx, `
		SELECT ext_id, tenant_id, domain_id, sip_password, enabled
		FROM ext_lookup($1, $2)`, in.Ext, in.Domain).
		Scan(&extID, &tenantID, &domainID, &sipPwd, &enabled)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			s.writeAudit(ctx, auditEntry{
				Action: "portal.login_fail", RemoteAddr: r.RemoteAddr,
				Detail: map[string]any{"ext": in.Ext, "domain": in.Domain, "reason": "unknown"},
			})
			writeErr(w, http.StatusUnauthorized, "bad credentials")
			return
		}
		writeErr(w, http.StatusInternalServerError, "db")
		return
	}
	if !enabled {
		writeErr(w, http.StatusForbidden, "extension disabled")
		return
	}
	// Tenant active?
	var status string
	_ = s.db.QueryRow(ctx, `SELECT status FROM tenants WHERE id = $1`, tenantID).Scan(&status)
	if status != "active" {
		writeErr(w, http.StatusForbidden, "tenant "+status)
		return
	}
	// Check portal lockout.
	var lockUntil *time.Time
	var fails int
	var must bool
	_ = s.db.QueryRow(ctx, `
		SELECT failed_attempts, locked_until, must_change_password
		FROM ext_portal_state WHERE ext_id = $1`, extID).Scan(&fails, &lockUntil, &must)
	if lockUntil != nil && lockUntil.After(time.Now()) {
		writeErr(w, http.StatusTooManyRequests,
			fmt.Sprintf("locked until %s", lockUntil.Format(time.RFC3339)))
		return
	}
	// Compare passwords — the SIP password is plaintext in the DB because
	// that's how FS digest-auth needs it. Use constant-time compare.
	if sipPwd == nil || subtle.ConstantTimeCompare([]byte(*sipPwd), []byte(in.Password)) != 1 {
		s.portalRecordFail(ctx, extID, tenantID)
		s.writeAudit(ctx, auditEntry{
			TenantID: &tenantID, Action: "portal.login_fail",
			TargetKind: "ext", TargetID: strconv.Itoa(extID),
			RemoteAddr: r.RemoteAddr,
			Detail: map[string]any{"ext": in.Ext, "domain": in.Domain, "reason": "bad_password"},
		})
		writeErr(w, http.StatusUnauthorized, "bad credentials")
		return
	}
	// Mint or reuse a shadow tenant_users row with role='user' that points
	// back to the ext. We store the pointer in display_name as
	// "ext_id|name|domain|tenant_id". A no-op bcrypt is used for its
	// password column (not used).
	noopHash, _ := bcrypt.GenerateFromPassword([]byte("portal-shadow"), 4)
	ptr := fmt.Sprintf("%d|%s|%s|%d", extID, in.Ext, in.Domain, tenantID)
	var userID int
	err = s.db.QueryRow(ctx, `
		INSERT INTO tenant_users (username, password_hash, role, tenant_id, display_name, enabled)
		VALUES ($1, $2, 'user', $3, $4, true)
		ON CONFLICT (username) DO UPDATE
		   SET tenant_id = EXCLUDED.tenant_id, display_name = EXCLUDED.display_name,
		       enabled = true, last_login_at = now()
		RETURNING id
	`, "portal:"+in.Ext+"@"+in.Domain, string(noopHash), tenantID, ptr).Scan(&userID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	var sid string
	if err := s.db.QueryRow(ctx, `
		INSERT INTO tenant_sessions (user_id, expires_at, remote_addr, user_agent)
		VALUES ($1, now() + $2::interval, $3, $4) RETURNING id::text
	`, userID, s.sessionTTL.String(), r.RemoteAddr, r.UserAgent()).Scan(&sid); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.portalClearFail(ctx, extID)
	http.SetCookie(w, &http.Cookie{
		Name:  portalCookieName, Value: sid, Path: "/",
		HttpOnly: true, SameSite: http.SameSiteStrictMode,
		Secure: !s.devMode, Expires: time.Now().Add(s.sessionTTL),
	})
	s.writeAudit(ctx, auditEntry{
		ActorUserID: &userID, ActorName: "portal:" + in.Ext + "@" + in.Domain, ActorRole: "user",
		TenantID: &tenantID, Action: "portal.login_success",
		TargetKind: "ext", TargetID: strconv.Itoa(extID), RemoteAddr: r.RemoteAddr,
	})
	writeJSON(w, 200, map[string]any{
		"ext": in.Ext, "domain": in.Domain, "tenant_id": tenantID,
		"must_change_password": must,
	})
}

func (s *server) portalRecordFail(ctx context.Context, extID, tenantID int) {
	_, _ = s.db.Exec(ctx, `
		INSERT INTO ext_portal_state (ext_id, tenant_id, failed_attempts, locked_until)
		VALUES ($1, $2, 1, NULL)
		ON CONFLICT (ext_id) DO UPDATE
		   SET failed_attempts = ext_portal_state.failed_attempts + 1,
		       locked_until = CASE WHEN ext_portal_state.failed_attempts + 1 >= $3
		                           THEN now() + $4::interval
		                           ELSE ext_portal_state.locked_until END
	`, extID, tenantID, maxPortalAttempts, portalLockout.String())
}

func (s *server) portalClearFail(ctx context.Context, extID int) {
	_, _ = s.db.Exec(ctx, `
		UPDATE ext_portal_state SET failed_attempts = 0, locked_until = NULL,
		                            last_login_at = now()
		WHERE ext_id = $1`, extID)
}

func (s *server) handlePortalLogout(w http.ResponseWriter, r *http.Request, ps *portalSession) {
	_, _ = s.db.Exec(r.Context(), `DELETE FROM tenant_sessions WHERE id = $1`, ps.ID)
	http.SetCookie(w, &http.Cookie{Name: portalCookieName, Value: "", Path: "/", MaxAge: -1})
	writeJSON(w, 200, map[string]string{"ok": "1"})
}

func (s *server) handlePortalMe(w http.ResponseWriter, r *http.Request, ps *portalSession) {
	ctx := r.Context()
	var dnd, must bool
	var cfwdMode string
	var cfwdNum *string
	var prefDID *int
	_ = s.db.QueryRow(ctx, `
		SELECT dnd, cfwd_mode, cfwd_number, preferred_outbound_did, must_change_password
		FROM ext_portal_state WHERE ext_id = $1`, ps.ExtID).
		Scan(&dnd, &cfwdMode, &cfwdNum, &prefDID, &must)
	writeJSON(w, 200, map[string]any{
		"ext": ps.ExtName, "domain": ps.Domain, "tenant_id": ps.TenantID,
		"dnd": dnd, "cfwd_mode": cfwdMode, "cfwd_number": cfwdNum,
		"preferred_outbound_did": prefDID,
		"must_change_password":   must,
	})
}

// GET /api/portal/cdr?days=30 — user's own calls.
func (s *server) handlePortalCDR(w http.ResponseWriter, r *http.Request, ps *portalSession) {
	days, _ := strconv.Atoi(r.URL.Query().Get("days"))
	if days <= 0 || days > 90 {
		days = 7
	}
	rows, err := s.db.Query(r.Context(), `
		SELECT uuid::text,
		       EXTRACT(EPOCH FROM start_stamp)::BIGINT,
		       COALESCE(EXTRACT(EPOCH FROM answer_stamp), 0)::BIGINT,
		       duration, billsec,
		       caller_id_number, destination_number,
		       cdr_direction_of(destination_number), hangup_cause,
		       recording_object_key IS NOT NULL
		FROM cdr WHERE tenant_id = $1
		  AND start_stamp >= now() - $2::int * INTERVAL '1 day'
		  AND ($3 IN (caller_id_number, destination_number))
		ORDER BY start_stamp DESC LIMIT 200
	`, ps.TenantID, days, ps.ExtName)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var uuid, cause, dir string
		var start, ans int64
		var dur, bill int
		var cidN, dst *string
		var hasRec bool
		if err := rows.Scan(&uuid, &start, &ans, &dur, &bill,
			&cidN, &dst, &dir, &cause, &hasRec); err != nil {
			continue
		}
		out = append(out, map[string]any{
			"uuid": uuid, "start": start, "answer": ans,
			"duration": dur, "billsec": bill,
			"caller_num": cidN, "destination": dst,
			"direction": dir, "hangup": cause, "has_recording": hasRec,
		})
	}
	writeJSON(w, 200, out)
}

// POST /api/portal/password  {old_password, new_password}
func (s *server) handlePortalChangePassword(w http.ResponseWriter, r *http.Request, ps *portalSession) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	var in changePasswordReq
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "bad json")
		return
	}
	if len(in.NewPassword) < minAdminPassword {
		writeErr(w, http.StatusBadRequest, "new password too short")
		return
	}
	if in.NewPassword == "1234" || in.NewPassword == in.OldPassword || in.NewPassword == ps.ExtName {
		writeErr(w, http.StatusBadRequest, "new password too weak")
		return
	}
	ctx := r.Context()
	var current string
	if err := s.db.QueryRow(ctx, `
		SELECT value FROM directory_domain_user_parameters
		WHERE parent_id = $1 AND name = 'password'`, ps.ExtID).Scan(&current); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if subtle.ConstantTimeCompare([]byte(current), []byte(in.OldPassword)) != 1 {
		writeErr(w, http.StatusUnauthorized, "old password wrong")
		return
	}
	tx, _ := s.db.Begin(ctx)
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `
		UPDATE directory_domain_user_parameters SET value = $2
		WHERE parent_id = $1 AND name = 'password'`, ps.ExtID, in.NewPassword); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Mirror into vm-password if present.
	_, _ = tx.Exec(ctx, `
		UPDATE directory_domain_user_parameters SET value = $2
		WHERE parent_id = $1 AND name = 'vm-password'`, ps.ExtID, in.NewPassword)
	// Clear must_change flag + any lockout.
	_, _ = tx.Exec(ctx, `
		UPDATE ext_portal_state SET must_change_password = false,
		    failed_attempts = 0, locked_until = NULL, updated_at = now()
		WHERE ext_id = $1`, ps.ExtID)
	// Logout every other session of this ext user.
	_, _ = tx.Exec(ctx, `
		DELETE FROM tenant_sessions WHERE user_id = $1 AND id <> $2`,
		ps.UserID, ps.ID)
	if err := tx.Commit(ctx); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.writeAudit(ctx, auditEntry{
		ActorUserID: &ps.UserID, ActorName: "portal:" + ps.ExtName, ActorRole: "user",
		TenantID: &ps.TenantID, Action: "portal.change_password",
		TargetKind: "ext", TargetID: strconv.Itoa(ps.ExtID),
		RemoteAddr: r.RemoteAddr,
	})
	writeJSON(w, 200, map[string]string{
		"ok": "1",
		"warning": "your SIP device must register again with the new password; cache reload may be needed",
	})
}

// PUT /api/portal/state  — DND, call forward, preferred outbound CLI.
type portalStateReq struct {
	DND                  *bool   `json:"dnd"`
	CFwdMode             *string `json:"cfwd_mode"`
	CFwdNumber           *string `json:"cfwd_number"`
	PreferredOutboundDID *int    `json:"preferred_outbound_did"`
}

func (s *server) handlePortalState(w http.ResponseWriter, r *http.Request, ps *portalSession) {
	if r.Method != http.MethodPut {
		writeErr(w, http.StatusMethodNotAllowed, "PUT only")
		return
	}
	var in portalStateReq
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "bad json")
		return
	}
	ctx := r.Context()
	// Validate preferred_outbound_did belongs to this tenant.
	if in.PreferredOutboundDID != nil {
		var tt int
		if err := s.db.QueryRow(ctx,
			`SELECT tenant_id FROM tenant_dids WHERE id = $1`, *in.PreferredOutboundDID).Scan(&tt); err != nil {
			writeErr(w, http.StatusBadRequest, "did not found")
			return
		}
		if tt != ps.TenantID {
			writeErr(w, http.StatusForbidden, "did not in tenant")
			return
		}
	}
	setParts := []string{"updated_at = now()"}
	args := []any{ps.ExtID}
	if in.DND != nil {
		args = append(args, *in.DND)
		setParts = append(setParts, fmt.Sprintf("dnd = $%d", len(args)))
	}
	if in.CFwdMode != nil {
		args = append(args, *in.CFwdMode)
		setParts = append(setParts, fmt.Sprintf("cfwd_mode = $%d", len(args)))
	}
	if in.CFwdNumber != nil {
		args = append(args, *in.CFwdNumber)
		setParts = append(setParts, fmt.Sprintf("cfwd_number = NULLIF($%d,'')", len(args)))
	}
	if in.PreferredOutboundDID != nil {
		args = append(args, *in.PreferredOutboundDID)
		setParts = append(setParts, fmt.Sprintf("preferred_outbound_did = $%d", len(args)))
	}
	q := `UPDATE ext_portal_state SET ` + strings.Join(setParts, ", ") + ` WHERE ext_id = $1`
	if _, err := s.db.Exec(ctx, q, args...); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	s.writeAudit(ctx, auditEntry{
		ActorUserID: &ps.UserID, ActorName: "portal:" + ps.ExtName, ActorRole: "user",
		TenantID: &ps.TenantID, Action: "portal.update_state",
		TargetKind: "ext", TargetID: strconv.Itoa(ps.ExtID),
		RemoteAddr: r.RemoteAddr,
		Detail: map[string]any{"dnd": in.DND, "cfwd_mode": in.CFwdMode, "cfwd_number": in.CFwdNumber, "outbound_did_id": in.PreferredOutboundDID},
	})
	writeJSON(w, 200, map[string]string{"ok": "1"})
}

// GET /api/portal/directory — list other extensions in my tenant.
func (s *server) handlePortalDirectory(w http.ResponseWriter, r *http.Request, ps *portalSession) {
	rows, err := s.db.Query(r.Context(), `
		SELECT du.name, du.description
		FROM directory_domain_users du
		JOIN directory_domains d ON d.id = du.parent_id
		WHERE d.tenant_id = $1 AND du.id <> $2
		ORDER BY du.name LIMIT 200
	`, ps.TenantID, ps.ExtID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var ext, desc string
		if err := rows.Scan(&ext, &desc); err == nil {
			out = append(out, map[string]any{"ext": ext, "description": desc})
		}
	}
	writeJSON(w, 200, out)
}

// GET /api/portal/dids — DIDs the ext may present as caller-id (outbound).
func (s *server) handlePortalDIDs(w http.ResponseWriter, r *http.Request, ps *portalSession) {
	rows, err := s.db.Query(r.Context(), `
		SELECT id, number, direction, description
		FROM tenant_dids WHERE tenant_id = $1 AND direction IN ('outbound','both')
		AND enabled ORDER BY number`, ps.TenantID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id int
		var num, dir string
		var desc *string
		if err := rows.Scan(&id, &num, &dir, &desc); err == nil {
			out = append(out, map[string]any{
				"id": id, "number": num, "direction": dir, "description": desc,
			})
		}
	}
	writeJSON(w, 200, out)
}
