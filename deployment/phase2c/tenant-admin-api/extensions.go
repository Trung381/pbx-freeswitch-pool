package main

// Extension management (Phase 2d).
//
// Writes directly into CustomPBX's directory_* tables so a running FreeSWITCH
// serves the new row after the next directory reload. The custompbx-host
// container caches directory + dialplan in RAM; the caller flagged that
// fact, and we do not try to force a reload from here — the operator runs
// `docker restart custompbx-host` at the end of a maintenance window, or we
// pg_notify a channel custompbx already listens on if that ever lands. This
// means a freshly created extension is in the DB immediately but the FS
// won't register the account until the next cache refresh; the UI calls out
// that lag.
//
// RBAC:
//   superadmin can act on any tenant; tenant_admin is pinned to its tenant.
//   handleTenantsItem enforces the tenant-scoping check before we get here.

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

type extCreateReq struct {
	Ext              string `json:"ext"`
	DomainName       string `json:"domain_name"`
	Description      string `json:"description"`
	CallerIDName     string `json:"caller_id_name"`
	OutboundDIDID    *int   `json:"outbound_did_id"`
	Enabled          bool   `json:"enabled"`
	InitialPassword  string `json:"initial_password"`
}

type extUpdateReq struct {
	Description   *string `json:"description"`
	CallerIDName  *string `json:"caller_id_name"`
	OutboundDIDID *int    `json:"outbound_did_id"`
	Enabled       *bool   `json:"enabled"`
	DND           *bool   `json:"dnd"`
	CFwdMode      *string `json:"cfwd_mode"`
	CFwdNumber    *string `json:"cfwd_number"`
}

// generatePassword returns a URL-safe 16-char password.
func generatePassword() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return strings.TrimRight(base64.URLEncoding.EncodeToString(b), "=")
}

// -----------------------------------------------------------------------
// /api/tenants/:id/extensions           GET (list) POST (create)
// /api/tenants/:id/extensions/:ext_id   GET, PUT, DELETE
// /api/tenants/:id/extensions/:ext_id/password  POST → new random SIP pwd
// -----------------------------------------------------------------------

func (s *server) tenantExtensionsCRUD(w http.ResponseWriter, r *http.Request, tenantID int, se *session, extSub []string) {
	// extSub[0] = ext_id or ""; extSub[1] = "password" | ""
	if len(extSub) == 0 || extSub[0] == "" {
		switch r.Method {
		case http.MethodGet:
			s.listExtensionsRich(w, r, tenantID)
		case http.MethodPost:
			if !roleAllowsWrite(se.Role) { writeErr(w, http.StatusForbidden, "forbidden"); return }
			if !roleAllowsWrite(se.Role) { writeErr(w, 403, "forbidden"); return }
			s.createExtension(w, r, se, tenantID)
		default:
			writeErr(w, http.StatusMethodNotAllowed, "method")
		}
		return
	}
	extID, err := strconv.Atoi(extSub[0])
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad ext id")
		return
	}
	// Verify ext belongs to tenant.
	var extTenant int
	err = s.db.QueryRow(r.Context(), `
		SELECT d.tenant_id FROM directory_domain_users du
		JOIN directory_domains d ON d.id = du.parent_id
		WHERE du.id = $1`, extID).Scan(&extTenant)
	if err != nil {
		writeErr(w, http.StatusNotFound, "ext not found")
		return
	}
	if extTenant != tenantID {
		writeErr(w, http.StatusForbidden, "ext not in tenant")
		return
	}
	sub := ""
	if len(extSub) > 1 {
		sub = extSub[1]
	}
	switch sub {
	case "password":
		if !roleAllowsWrite(se.Role) { writeErr(w, 403, "forbidden"); return }
		s.resetExtPassword(w, r, se, tenantID, extID)
	case "":
		switch r.Method {
		case http.MethodGet:
			s.getExtension(w, r, extID)
		case http.MethodPut:
			if !roleAllowsWrite(se.Role) { writeErr(w, 403, "forbidden"); return }
			s.updateExtension(w, r, se, tenantID, extID)
		case http.MethodDelete:
			if !roleAllowsWrite(se.Role) { writeErr(w, 403, "forbidden"); return }
			s.deleteExtension(w, r, se, tenantID, extID)
		default:
			writeErr(w, http.StatusMethodNotAllowed, "method")
		}
	default:
		writeErr(w, http.StatusNotFound, "unknown")
	}
}

// listExtensionsRich: ext basic fields + portal state + caller-id params.
func (s *server) listExtensionsRich(w http.ResponseWriter, r *http.Request, tenantID int) {
	rows, err := s.db.Query(r.Context(), `
		SELECT du.id, du.name, d.name, du.enabled, du.description,
		       COALESCE(s.dnd, false), COALESCE(s.cfwd_mode, 'none'),
		       s.cfwd_number, s.preferred_outbound_did,
		       COALESCE(s.must_change_password, false),
		       (SELECT value FROM directory_domain_user_variables v
		          WHERE v.parent_id = du.id AND v.name = 'effective_caller_id_name' LIMIT 1),
		       (SELECT value FROM directory_domain_user_variables v
		          WHERE v.parent_id = du.id AND v.name = 'effective_caller_id_number' LIMIT 1)
		FROM directory_domain_users du
		JOIN directory_domains d ON d.id = du.parent_id
		LEFT JOIN ext_portal_state s ON s.ext_id = du.id
		WHERE d.tenant_id = $1
		ORDER BY d.name, du.name
	`, tenantID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id int
		var name, domain, desc, cfwdMode string
		var enabled, dnd, must bool
		var cfwdNum, cidName, cidNum *string
		var prefDID *int
		if err := rows.Scan(&id, &name, &domain, &enabled, &desc, &dnd, &cfwdMode,
			&cfwdNum, &prefDID, &must, &cidName, &cidNum); err != nil {
			continue
		}
		out = append(out, map[string]any{
			"id": id, "ext": name, "domain": domain, "enabled": enabled,
			"description": desc, "dnd": dnd,
			"cfwd_mode": cfwdMode, "cfwd_number": cfwdNum,
			"outbound_did_id": prefDID, "must_change_password": must,
			"caller_id_name": cidName, "caller_id_number": cidNum,
		})
	}
	writeJSON(w, 200, out)
}

func (s *server) getExtension(w http.ResponseWriter, r *http.Request, extID int) {
	row := s.db.QueryRow(r.Context(), `
		SELECT du.id, du.name, d.name, du.enabled, du.description,
		       COALESCE(s.dnd, false), COALESCE(s.cfwd_mode, 'none'),
		       s.cfwd_number, s.preferred_outbound_did,
		       COALESCE(s.must_change_password, false)
		FROM directory_domain_users du
		JOIN directory_domains d ON d.id = du.parent_id
		LEFT JOIN ext_portal_state s ON s.ext_id = du.id
		WHERE du.id = $1`, extID)
	var id int
	var name, domain, desc, cfwdMode string
	var enabled, dnd, must bool
	var cfwdNum *string
	var prefDID *int
	if err := row.Scan(&id, &name, &domain, &enabled, &desc, &dnd, &cfwdMode,
		&cfwdNum, &prefDID, &must); err != nil {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	writeJSON(w, 200, map[string]any{
		"id": id, "ext": name, "domain": domain, "enabled": enabled,
		"description": desc, "dnd": dnd,
		"cfwd_mode": cfwdMode, "cfwd_number": cfwdNum,
		"outbound_did_id": prefDID, "must_change_password": must,
	})
}

func (s *server) createExtension(w http.ResponseWriter, r *http.Request, se *session, tenantID int) {
	var in extCreateReq
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "bad json")
		return
	}
	if in.Ext == "" || in.DomainName == "" {
		writeErr(w, http.StatusBadRequest, "ext and domain_name required")
		return
	}
	// Enforce plan_extensions_max (0 = unlimited).
	var maxExt, haveExt int
	_ = s.db.QueryRow(r.Context(), `SELECT plan_extensions_max FROM tenants WHERE id = $1`, tenantID).Scan(&maxExt)
	_ = s.db.QueryRow(r.Context(), `
		SELECT count(*) FROM directory_domain_users du
		JOIN directory_domains d ON d.id = du.parent_id WHERE d.tenant_id = $1`, tenantID).Scan(&haveExt)
	if maxExt > 0 && haveExt >= maxExt {
		writeErr(w, http.StatusConflict, fmt.Sprintf("plan_extensions_max reached (%d)", maxExt))
		return
	}
	// Resolve domain id (must belong to tenant).
	var domainID int
	err := s.db.QueryRow(r.Context(), `
		SELECT id FROM directory_domains WHERE name = $1 AND tenant_id = $2
	`, in.DomainName, tenantID).Scan(&domainID)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "domain not found in this tenant")
		return
	}
	pw := in.InitialPassword
	if pw == "" {
		pw = generatePassword()
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer tx.Rollback(r.Context())

	// Position: next slot in the domain.
	var nextPos int
	_ = tx.QueryRow(r.Context(),
		`SELECT COALESCE(MAX(position),0)+1 FROM directory_domain_users WHERE parent_id = $1`, domainID).
		Scan(&nextPos)

	var extID int
	err = tx.QueryRow(r.Context(), `
		INSERT INTO directory_domain_users (parent_id, position, enabled, name,
		    cache, cidr, number_alias, description)
		VALUES ($1, $2, $3, $4, 0, '', '', COALESCE($5,''))
		RETURNING id`, domainID, nextPos, in.Enabled || true, in.Ext, in.Description).Scan(&extID)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// password + a1-hash left absent (FS falls back to password); set password only.
	if _, err := tx.Exec(r.Context(), `
		INSERT INTO directory_domain_user_parameters (parent_id, position, enabled, name, value, description)
		VALUES ($1, 1, true, 'password', $2, '')`, extID, pw); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// vm-password = password by default so voicemail works.
	_, _ = tx.Exec(r.Context(), `
		INSERT INTO directory_domain_user_parameters (parent_id, position, enabled, name, value, description)
		VALUES ($1, 2, true, 'vm-password', $2, '') ON CONFLICT DO NOTHING`, extID, pw)

	if in.CallerIDName != "" {
		_, _ = tx.Exec(r.Context(), `
			INSERT INTO directory_domain_user_variables (parent_id, position, enabled, name, value, description)
			VALUES ($1, 1, true, 'effective_caller_id_name', $2, '')`, extID, in.CallerIDName)
	}
	// Store user_context so dialplan "default" applies.
	_, _ = tx.Exec(r.Context(), `
		INSERT INTO directory_domain_user_variables (parent_id, position, enabled, name, value, description)
		VALUES ($1, 2, true, 'user_context', 'default', '')`, extID)
	_, _ = tx.Exec(r.Context(), `
		INSERT INTO ext_portal_state (ext_id, tenant_id, preferred_outbound_did, must_change_password)
		VALUES ($1, $2, $3, false)`, extID, tenantID, in.OutboundDIDID)

	if err := tx.Commit(r.Context()); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.auditFromSession(r, se, "ext.create", "ext", strconv.Itoa(extID), map[string]any{
		"name": in.Ext, "domain": in.DomainName, "tenant_id": tenantID,
	})
	writeJSON(w, 201, map[string]any{
		"id": extID, "ext": in.Ext, "domain": in.DomainName,
		"password": pw, // returned ONCE, never again
		"note":     "sẽ tự áp dụng trong ≤ 1 phút (khi không có cuộc gọi đang diễn ra)",
	})
}

func (s *server) updateExtension(w http.ResponseWriter, r *http.Request, se *session, tenantID, extID int) {
	var in extUpdateReq
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "bad json")
		return
	}
	ctx := r.Context()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer tx.Rollback(ctx)

	if in.Description != nil {
		if _, err := tx.Exec(ctx,
			`UPDATE directory_domain_users SET description = $2 WHERE id = $1`,
			extID, *in.Description); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if in.Enabled != nil {
		if _, err := tx.Exec(ctx,
			`UPDATE directory_domain_users SET enabled = $2 WHERE id = $1`,
			extID, *in.Enabled); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if in.CallerIDName != nil {
		if _, err := tx.Exec(ctx, `
			INSERT INTO directory_domain_user_variables (parent_id, position, enabled, name, value, description)
			VALUES ($1, 1, true, 'effective_caller_id_name', $2, '')
			ON CONFLICT (name, parent_id) DO UPDATE SET value = EXCLUDED.value
		`, extID, *in.CallerIDName); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	// portal-state side (DND / cfwd / preferred DID)
	setParts := []string{}
	setArgs := []any{extID, tenantID}
	if in.DND != nil {
		setArgs = append(setArgs, *in.DND)
		setParts = append(setParts, fmt.Sprintf("dnd = $%d", len(setArgs)))
	}
	if in.CFwdMode != nil {
		setArgs = append(setArgs, *in.CFwdMode)
		setParts = append(setParts, fmt.Sprintf("cfwd_mode = $%d", len(setArgs)))
	}
	if in.CFwdNumber != nil {
		setArgs = append(setArgs, *in.CFwdNumber)
		setParts = append(setParts, fmt.Sprintf("cfwd_number = NULLIF($%d,'')", len(setArgs)))
	}
	if in.OutboundDIDID != nil {
		setArgs = append(setArgs, *in.OutboundDIDID)
		setParts = append(setParts, fmt.Sprintf("preferred_outbound_did = $%d", len(setArgs)))
	}
	if len(setParts) > 0 {
		q := `INSERT INTO ext_portal_state (ext_id, tenant_id) VALUES ($1, $2)
		      ON CONFLICT (ext_id) DO UPDATE SET ` + strings.Join(setParts, ", ") +
			", updated_at = now()"
		if _, err := tx.Exec(ctx, q, setArgs...); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if err := tx.Commit(ctx); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.auditFromSession(r, se, "ext.update", "ext", strconv.Itoa(extID), nil)
	writeJSON(w, 200, map[string]string{"ok": "1"})
}

func (s *server) deleteExtension(w http.ResponseWriter, r *http.Request, se *session, tenantID, extID int) {
	// Guard well-known default-tenant extensions 1001-1004/1098/1099 — the
	// parent session explicitly asked that they stay put.
	var name string
	_ = s.db.QueryRow(r.Context(),
		`SELECT name FROM directory_domain_users WHERE id = $1`, extID).Scan(&name)
	if tenantID == 1 && isProtectedDefaultExt(name) {
		writeErr(w, http.StatusConflict, "default-tenant ext is protected")
		return
	}
	if _, err := s.db.Exec(r.Context(),
		`DELETE FROM directory_domain_users WHERE id = $1`, extID); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	s.auditFromSession(r, se, "ext.delete", "ext", strconv.Itoa(extID),
		map[string]any{"name": name})
	writeJSON(w, 200, map[string]string{"ok": "1"})
}

func isProtectedDefaultExt(name string) bool {
	switch name {
	case "1001", "1002", "1003", "1004", "1098", "1099":
		return true
	}
	return false
}

type extPwdResp struct {
	OK       string `json:"ok"`
	Password string `json:"password"`
	Note     string `json:"note"`
}

func (s *server) resetExtPassword(w http.ResponseWriter, r *http.Request, se *session, tenantID, extID int) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	pw := generatePassword()
	ctx := r.Context()
	if _, err := s.db.Exec(ctx, `
		UPDATE directory_domain_user_parameters SET value = $2
		WHERE parent_id = $1 AND name = 'password'
	`, extID, pw); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Also reset the portal-state lockout so the user can log back in.
	_, _ = s.db.Exec(ctx, `
		INSERT INTO ext_portal_state (ext_id, tenant_id, failed_attempts, locked_until, must_change_password)
		VALUES ($1, $2, 0, NULL, false)
		ON CONFLICT (ext_id) DO UPDATE SET failed_attempts = 0, locked_until = NULL,
		    must_change_password = false, updated_at = now()
	`, extID, tenantID)
	s.auditFromSession(r, se, "ext.reset_password", "ext", strconv.Itoa(extID), nil)
	writeJSON(w, 200, extPwdResp{
		OK: "1", Password: pw,
		Note: "miPhone / device must re-register with the new SIP password; cache reload needed in FS",
	})
}

// ------------------------------------------------------------------
// DID → inbound dialplan binding. POST /api/tenants/:id/dids/:did_id/assign
// body: {"to_ext": "1099"}
// Creates/updates the `inbound_<DID>` dialplan extension in the public
// context exactly like inbound_02899962638 is laid out.
// ------------------------------------------------------------------

type assignReq struct {
	ToExt string `json:"to_ext"`
}

func (s *server) assignDIDInbound(w http.ResponseWriter, r *http.Request, se *session, tenantID, didID int) {
	var in assignReq
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "bad json")
		return
	}
	if !destExtRE.MatchString(in.ToExt) {
		writeErr(w, http.StatusBadRequest, "to_ext must be an ext number or a template trigger (letters, digits, _)")
		return
	}
	ctx := r.Context()
	var number string
	var didTenant int
	if err := s.db.QueryRow(ctx,
		`SELECT number, tenant_id FROM tenant_dids WHERE id = $1`, didID).
		Scan(&number, &didTenant); err != nil {
		writeErr(w, http.StatusNotFound, "did not found")
		return
	}
	if didTenant != tenantID {
		writeErr(w, http.StatusForbidden, "did not in tenant")
		return
	}
	// Resolve the tenant's primary domain name — first domain of the tenant.
	var domainName string
	if err := s.db.QueryRow(ctx,
		`SELECT name FROM directory_domains WHERE tenant_id = $1 ORDER BY id LIMIT 1`,
		tenantID).Scan(&domainName); err != nil {
		writeErr(w, http.StatusBadRequest, "tenant has no SIP domain")
		return
	}
	// Resolve public context id.
	var pubCtxID int
	if err := s.db.QueryRow(ctx,
		`SELECT id FROM dialplan_contexts WHERE name = 'public' LIMIT 1`).Scan(&pubCtxID); err != nil {
		writeErr(w, http.StatusInternalServerError, "no public context")
		return
	}
	extName := "inbound_" + number
	tx, err := s.db.Begin(ctx)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer tx.Rollback(ctx)

	// Remove any prior dialplan rows for this DID so we do not stack conditions.
	var extensionID int
	err = tx.QueryRow(ctx, `
		SELECT id FROM dialplan_extensions WHERE context_id = $1 AND name = $2
	`, pubCtxID, extName).Scan(&extensionID)
	if err == nil {
		_, _ = tx.Exec(ctx, `DELETE FROM dialplan_extensions WHERE id = $1`, extensionID)
	} else if !errors.Is(err, pgx.ErrNoRows) {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	// pick next free position (keep guard at 0 if present).
	var pos int
	_ = tx.QueryRow(ctx,
		`SELECT COALESCE(MAX(position),0)+1 FROM dialplan_extensions WHERE context_id = $1`,
		pubCtxID).Scan(&pos)

	if err := tx.QueryRow(ctx, `
		INSERT INTO dialplan_extensions (position, context_id, name, continue, enabled)
		VALUES ($1, $2, $3, 'false', true) RETURNING id
	`, pos, pubCtxID, extName).Scan(&extensionID); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var condID int
	if err := tx.QueryRow(ctx, `
		INSERT INTO dialplan_conditions
		    (position, extension_id, field, expression, enabled,
		     break, regex, hour, mday, mon, mweek, wday,
		     date_time, time_of_day, year, minute, week, yday,
		     minday, tz_offset, dst)
		VALUES (1, $1, 'destination_number', $2, true,
		        '', '', '', '', '', '', '',
		        '', '', '', '', '', '',
		        '', '', '')
		RETURNING id
	`, extensionID, "^"+number+"$").Scan(&condID); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// Phase 2h: recordings go to a per-tenant, per-day folder so we can
	// index, quota and retain them by tenant_id. FreeSWITCH expands
	// strftime(%Y-%m-%d) inside the path, so a new day rolls into a new
	// subdir without any writer here firing again.
	actions := []struct {
		app, data string
	}{
		{"set", "domain_name=" + domainName},
		{"set", fmt.Sprintf("tenant_id=%d", tenantID)},
		{"set", "hangup_after_bridge=true"},
		{"set", "RECORD_STEREO=true"},
		{"set", fmt.Sprintf(
			"record_path=/var/lib/freeswitch/recordings/tenant_%d/${strftime(%%Y-%%m-%%d)}/${uuid}.wav",
			tenantID)},
		{"record_session", "${record_path}"},
		{"transfer", in.ToExt + " XML default"},
	}
	for i, a := range actions {
		if _, err := tx.Exec(ctx, `
			INSERT INTO dialplan_actions (position, condition_id, application, data, enabled)
			VALUES ($1, $2, $3, $4, true)`, i+1, condID, a.app, a.data); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if err := tx.Commit(ctx); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.auditFromSession(r, se, "did.assign_inbound", "did", strconv.Itoa(didID),
		map[string]any{"did_number": number, "to_ext": in.ToExt})
	writeJSON(w, 200, map[string]any{
		"ok": "1",
		"note": "sẽ tự áp dụng trong ≤ 1 phút (khi không có cuộc gọi đang diễn ra)",
	})
}
