package main

// Admin-user management for Phase 2d.
//
// Responsibilities:
//   - Change-password for the signed-in admin (must know old password).
//   - Superadmin can reset ANY admin's password, lock/unlock, disable, delete.
//   - Tenant_admin can CRUD *other* tenant_admin/supervisor accounts WITHIN
//     its own tenant only. Role elevation is refused.
//   - Login hardening: brute-force lockout (5 failures / 15 minutes).
//   - Enforce "last superadmin standing" — cannot delete/disable the only
//     enabled superadmin.
//
// Password changes + resets wipe the user's tenant_sessions so an attacker
// who already captured one cookie loses it immediately.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/bcrypt"
)

const (
	maxLoginAttempts   = 5
	lockoutDuration    = 15 * time.Minute
	minAdminPassword   = 8
)

type changePasswordReq struct {
	OldPassword string `json:"old_password"`
	NewPassword string `json:"new_password"`
}

// POST /api/me/password  — change own password.
func (s *server) handleChangeOwnPassword(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	se := sessionFromCtx(r)
	var in changePasswordReq
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "bad json")
		return
	}
	if len(in.NewPassword) < minAdminPassword {
		writeErr(w, http.StatusBadRequest, "new password too short")
		return
	}
	ctx := r.Context()
	var hash string
	if err := s.db.QueryRow(ctx,
		`SELECT password_hash FROM tenant_users WHERE id = $1`, se.UserID).Scan(&hash); err != nil {
		writeErr(w, http.StatusInternalServerError, "db")
		return
	}
	if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(in.OldPassword)); err != nil {
		writeErr(w, http.StatusUnauthorized, "old password wrong")
		return
	}
	newHash, _ := bcrypt.GenerateFromPassword([]byte(in.NewPassword), 12)
	if _, err := s.db.Exec(ctx, `
		UPDATE tenant_users
		SET password_hash = $2, must_change_password = false,
		    failed_attempts = 0, locked_until = NULL
		WHERE id = $1`, se.UserID, string(newHash)); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Invalidate every other session of this user except the current one.
	_, _ = s.db.Exec(ctx,
		`DELETE FROM tenant_sessions WHERE user_id = $1 AND id <> $2`, se.UserID, se.ID)
	s.auditFromSession(r, se, "user.change_password", "user", strconv.Itoa(se.UserID), nil)
	writeJSON(w, 200, map[string]string{"ok": "1"})
}

// /api/admin-users           GET (list), POST (create)
// /api/admin-users/:id       GET, PUT (metadata), DELETE
// /api/admin-users/:id/password   POST  (reset)
// /api/admin-users/:id/enabled    PUT   ({enabled: bool})
//
// Scoping:
//   - superadmin sees everyone, can touch anyone except the "last superadmin".
//   - tenant_admin sees only its tenant's tenant_admin/supervisor/user rows,
//     and may only create/edit roles tenant_admin|supervisor|user there.
//   - supervisor and user accounts never reach these endpoints (403 via role gate).
func (s *server) handleAdminUsers(w http.ResponseWriter, r *http.Request) {
	se := sessionFromCtx(r)
	if se.Role != "superadmin" && se.Role != "tenant_admin" {
		writeErr(w, http.StatusForbidden, "forbidden")
		return
	}
	switch r.Method {
	case http.MethodGet:
		s.listAdminUsers(w, r, se)
	case http.MethodPost:
		s.createAdminUser(w, r, se)
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method")
	}
}

func (s *server) listAdminUsers(w http.ResponseWriter, r *http.Request, se *session) {
	var (
		q    string
		args []any
	)
	if se.Role == "superadmin" {
		q = `SELECT id, username, role, tenant_id, display_name, enabled,
		            must_change_password, failed_attempts, locked_until,
		            last_login_at, created_at
		     FROM tenant_users ORDER BY role, username`
	} else {
		q = `SELECT id, username, role, tenant_id, display_name, enabled,
		            must_change_password, failed_attempts, locked_until,
		            last_login_at, created_at
		     FROM tenant_users
		     WHERE tenant_id = $1 AND role IN ('tenant_admin','supervisor','user')
		     ORDER BY role, username`
		args = []any{*se.TenantID}
	}
	rows, err := s.db.Query(r.Context(), q, args...)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, fails int
		var uname, role string
		var tid *int
		var disp *string
		var enabled, must bool
		var locked, last *time.Time
		var created time.Time
		if err := rows.Scan(&id, &uname, &role, &tid, &disp, &enabled, &must,
			&fails, &locked, &last, &created); err != nil {
			continue
		}
		out = append(out, map[string]any{
			"id": id, "username": uname, "role": role, "tenant_id": tid,
			"display_name": disp, "enabled": enabled,
			"must_change_password": must,
			"failed_attempts":      fails, "locked_until": locked,
			"last_login_at":        last, "created_at": created,
		})
	}
	writeJSON(w, 200, out)
}

type adminCreateReq struct {
	Username    string `json:"username"`
	Password    string `json:"password"`
	Role        string `json:"role"`
	TenantID    *int   `json:"tenant_id"`
	DisplayName string `json:"display_name"`
}

func (s *server) createAdminUser(w http.ResponseWriter, r *http.Request, se *session) {
	var in adminCreateReq
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "bad json")
		return
	}
	if in.Username == "" || in.Password == "" || in.Role == "" {
		writeErr(w, http.StatusBadRequest, "username, password, role required")
		return
	}
	if len(in.Password) < minAdminPassword {
		writeErr(w, http.StatusBadRequest, "password too short")
		return
	}
	// RBAC on role + tenant combination.
	switch se.Role {
	case "superadmin":
		if in.Role != "superadmin" && in.Role != "tenant_admin" && in.Role != "supervisor" {
			writeErr(w, http.StatusBadRequest, "role must be superadmin|tenant_admin|supervisor")
			return
		}
		if in.Role == "superadmin" && in.TenantID != nil {
			writeErr(w, http.StatusBadRequest, "superadmin has no tenant_id")
			return
		}
		if in.Role != "superadmin" && in.TenantID == nil {
			writeErr(w, http.StatusBadRequest, "role needs tenant_id")
			return
		}
	case "tenant_admin":
		if in.Role != "tenant_admin" && in.Role != "supervisor" {
			writeErr(w, http.StatusForbidden, "tenant_admin may only create tenant_admin|supervisor")
			return
		}
		tid := *se.TenantID
		in.TenantID = &tid
	}
	hash, _ := bcrypt.GenerateFromPassword([]byte(in.Password), 12)
	var id int
	err := s.db.QueryRow(r.Context(), `
		INSERT INTO tenant_users (username, password_hash, role, tenant_id,
		                          display_name, created_by)
		VALUES ($1,$2,$3,$4,NULLIF($5,''),$6) RETURNING id
	`, in.Username, string(hash), in.Role, in.TenantID, in.DisplayName, se.UserID).Scan(&id)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	s.auditFromSession(r, se, "user.create", "user", strconv.Itoa(id), map[string]any{
		"username": in.Username, "role": in.Role, "tenant_id": in.TenantID,
	})
	writeJSON(w, 201, map[string]any{"id": id})
}

// adminUserCheckScope returns the target user row and whether the caller is
// allowed to touch it. errorMsg is non-empty when permission is refused.
func (s *server) adminUserCheckScope(ctx context.Context, se *session, targetID int) (role string, tenantID *int, enabled bool, errorMsg string, httpCode int) {
	err := s.db.QueryRow(ctx,
		`SELECT role, tenant_id, enabled FROM tenant_users WHERE id = $1`,
		targetID).Scan(&role, &tenantID, &enabled)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", nil, false, "not found", http.StatusNotFound
		}
		return "", nil, false, "db", http.StatusInternalServerError
	}
	switch se.Role {
	case "superadmin":
		return role, tenantID, enabled, "", 0
	case "tenant_admin":
		if tenantID == nil || *tenantID != *se.TenantID {
			return role, tenantID, enabled, "forbidden", http.StatusForbidden
		}
		// Tenant_admin cannot act on a superadmin, even "theirs".
		if role == "superadmin" {
			return role, tenantID, enabled, "forbidden", http.StatusForbidden
		}
		return role, tenantID, enabled, "", 0
	}
	return role, tenantID, enabled, "forbidden", http.StatusForbidden
}

// Returns true if the target is the last enabled superadmin.
func (s *server) isLastSuperadmin(ctx context.Context, targetID int) bool {
	var cnt int
	_ = s.db.QueryRow(ctx,
		`SELECT COUNT(*) FROM tenant_users WHERE role='superadmin' AND enabled AND id <> $1`,
		targetID).Scan(&cnt)
	return cnt == 0
}

func (s *server) handleAdminUserItem(w http.ResponseWriter, r *http.Request) {
	se := sessionFromCtx(r)
	if se.Role != "superadmin" && se.Role != "tenant_admin" {
		writeErr(w, http.StatusForbidden, "forbidden")
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/admin-users/"), "/")
	if parts[0] == "" {
		writeErr(w, http.StatusNotFound, "missing id")
		return
	}
	targetID, err := strconv.Atoi(parts[0])
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad id")
		return
	}
	targetRole, _, enabled, errMsg, code := s.adminUserCheckScope(r.Context(), se, targetID)
	if errMsg != "" {
		writeErr(w, code, errMsg)
		return
	}
	sub := ""
	if len(parts) > 1 {
		sub = parts[1]
	}
	switch sub {
	case "password":
		s.resetAdminPassword(w, r, se, targetID, targetRole)
	case "enabled":
		s.setAdminEnabled(w, r, se, targetID, targetRole, enabled)
	case "":
		switch r.Method {
		case http.MethodDelete:
			s.deleteAdmin(w, r, se, targetID, targetRole)
		default:
			writeErr(w, http.StatusMethodNotAllowed, "method")
		}
	default:
		writeErr(w, http.StatusNotFound, "unknown subresource")
	}
}

type resetPwdReq struct {
	NewPassword string `json:"new_password"`
}

func (s *server) resetAdminPassword(w http.ResponseWriter, r *http.Request, se *session, targetID int, targetRole string) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	var in resetPwdReq
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "bad json")
		return
	}
	if len(in.NewPassword) < minAdminPassword {
		writeErr(w, http.StatusBadRequest, "new password too short")
		return
	}
	hash, _ := bcrypt.GenerateFromPassword([]byte(in.NewPassword), 12)
	ctx := r.Context()
	if _, err := s.db.Exec(ctx, `
		UPDATE tenant_users
		SET password_hash = $2, must_change_password = true,
		    failed_attempts = 0, locked_until = NULL
		WHERE id = $1`, targetID, string(hash)); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Force relogin on every open session of that user.
	_, _ = s.db.Exec(ctx, `DELETE FROM tenant_sessions WHERE user_id = $1`, targetID)
	s.auditFromSession(r, se, "user.reset_password", "user", strconv.Itoa(targetID),
		map[string]any{"target_role": targetRole})
	writeJSON(w, 200, map[string]string{"ok": "1"})
}

type enabledReq struct {
	Enabled bool `json:"enabled"`
}

func (s *server) setAdminEnabled(w http.ResponseWriter, r *http.Request, se *session, targetID int, targetRole string, wasEnabled bool) {
	if r.Method != http.MethodPut {
		writeErr(w, http.StatusMethodNotAllowed, "PUT only")
		return
	}
	var in enabledReq
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "bad json")
		return
	}
	if !in.Enabled && targetRole == "superadmin" && s.isLastSuperadmin(r.Context(), targetID) {
		writeErr(w, http.StatusConflict, "cannot disable last superadmin")
		return
	}
	if _, err := s.db.Exec(r.Context(),
		`UPDATE tenant_users SET enabled = $2, locked_until = CASE WHEN $2 THEN NULL ELSE locked_until END WHERE id = $1`,
		targetID, in.Enabled); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !in.Enabled {
		_, _ = s.db.Exec(r.Context(),
			`DELETE FROM tenant_sessions WHERE user_id = $1`, targetID)
	}
	action := "user.disable"
	if in.Enabled {
		action = "user.enable"
	}
	s.auditFromSession(r, se, action, "user", strconv.Itoa(targetID),
		map[string]any{"was_enabled": wasEnabled})
	writeJSON(w, 200, map[string]string{"ok": "1"})
}

func (s *server) deleteAdmin(w http.ResponseWriter, r *http.Request, se *session, targetID int, targetRole string) {
	if targetID == se.UserID {
		writeErr(w, http.StatusConflict, "cannot delete yourself")
		return
	}
	if targetRole == "superadmin" && s.isLastSuperadmin(r.Context(), targetID) {
		writeErr(w, http.StatusConflict, "cannot delete last superadmin")
		return
	}
	if _, err := s.db.Exec(r.Context(),
		`DELETE FROM tenant_users WHERE id = $1`, targetID); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.auditFromSession(r, se, "user.delete", "user", strconv.Itoa(targetID),
		map[string]any{"target_role": targetRole})
	writeJSON(w, 200, map[string]string{"ok": "1"})
}

// Lockout helpers called from handleLogin.
func (s *server) recordLoginFailure(ctx context.Context, userID int) {
	_, _ = s.db.Exec(ctx, `
		UPDATE tenant_users SET failed_attempts = failed_attempts + 1,
		    locked_until = CASE WHEN failed_attempts + 1 >= $2
		                        THEN now() + $3::interval
		                        ELSE locked_until END
		WHERE id = $1`, userID, maxLoginAttempts, lockoutDuration.String())
}

func (s *server) clearLoginFailure(ctx context.Context, userID int) {
	_, _ = s.db.Exec(ctx, `
		UPDATE tenant_users SET failed_attempts = 0, locked_until = NULL,
		                       last_login_at = now()
		WHERE id = $1`, userID)
}
