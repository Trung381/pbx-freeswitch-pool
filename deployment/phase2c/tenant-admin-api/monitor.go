package main

// Phase 2j — live-call monitoring + listen/whisper/barge/hangup.
//
// FS ESL is the authoritative source for live channels. We never cache: a
// GET /api/tenants/:id/calls/live reads `show channels as json` each time,
// filters to the tenant's domain, and returns a trimmed view.
//
// Actions go back to FS via `originate` (for monitor sessions) or
// `uuid_kill` (for hangup). Each successful action writes a monitor_sessions
// row for audit.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ------------------- live call row -------------------

type liveCall struct {
	UUID       string  `json:"uuid"`
	Direction  string  `json:"direction"`
	Created    string  `json:"created"`
	DurationS  int     `json:"duration_s"`
	State      string  `json:"state"`
	CIDName    string  `json:"cid_name"`
	CIDNumber  string  `json:"cid_number"`
	Dest       string  `json:"destination"`
	Application string `json:"application"`
	ReadCodec  string  `json:"read_codec"`
	WriteCodec string  `json:"write_codec"`
	Context    string  `json:"context"`
	Domain     string  `json:"domain"`
	Presence   string  `json:"presence_id"`
	Tenant     string  `json:"tenant_slug,omitempty"`
	Recording  bool    `json:"recording"`
	BLegUUID   string  `json:"b_leg_uuid,omitempty"`
}

var durRe = regexp.MustCompile(`^(\d+)-(\d+)$`)

// GET /api/tenants/:id/calls/live
func (s *server) handleLiveCalls(w http.ResponseWriter, r *http.Request, tenantID int, se *session) {
	if !canMonitor(se.Role) {
		writeErr(w, http.StatusForbidden, "monitor forbidden")
		return
	}
	calls, err := s.fetchLiveCalls(r.Context(), &tenantID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Also return concurrency stats.
	var active, ringing int
	for _, c := range calls {
		switch strings.ToUpper(c.State) {
		case "CS_EXECUTE", "CS_EXCHANGE_MEDIA":
			active++
		case "CS_ROUTING", "CS_INIT", "CS_CONSUME_MEDIA", "CS_HIBERNATE":
			ringing++
		}
	}
	// Tenant concurrent_max for the bar.
	var maxC int
	_ = s.db.QueryRow(r.Context(),
		`SELECT COALESCE(concurrent_max,0) FROM tenants WHERE id=$1`, tenantID).Scan(&maxC)
	writeJSON(w, 200, map[string]any{
		"calls":          calls,
		"active":         active,
		"ringing":        ringing,
		"total":          len(calls),
		"concurrent_max": maxC,
	})
}

// GET /api/calls/live (superadmin, cross-tenant)
func (s *server) handleLiveCallsGlobal(w http.ResponseWriter, r *http.Request) {
	se := sessionFromCtx(r)
	if se.Role != "superadmin" {
		writeErr(w, http.StatusForbidden, "superadmin only")
		return
	}
	calls, err := s.fetchLiveCalls(r.Context(), nil)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"calls": calls, "total": len(calls)})
}

// fetchLiveCalls pulls `show channels as json` and filters. tenantID nil =
// global. When tenantID is set, only channels whose presence/domain matches
// one of that tenant's directory_domains are returned.
func (s *server) fetchLiveCalls(ctx context.Context, tenantID *int) ([]liveCall, error) {
	client := newESL()
	out, err := client.api("show channels as json")
	if err != nil {
		return nil, fmt.Errorf("esl show channels: %w", err)
	}
	// FS returns `{"row_count":N,"rows":[{...},...]}` or `"0 total." ` if empty.
	out = strings.TrimSpace(out)
	if out == "" || strings.HasPrefix(out, "0 total") {
		return []liveCall{}, nil
	}
	var parsed struct {
		Rows []map[string]string `json:"rows"`
	}
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		return nil, fmt.Errorf("parse json: %w (out=%q)", err, truncate(out, 200))
	}
	// Tenant domain whitelist.
	var allowedDomains map[string]bool
	var slugByDomain map[string]string
	var err2 error
	if tenantID != nil {
		allowedDomains, slugByDomain, err2 = s.tenantDomainFilter(ctx, []int{*tenantID})
	} else {
		allowedDomains, slugByDomain, err2 = s.allTenantDomains(ctx)
	}
	if err2 != nil {
		return nil, err2
	}
	now := time.Now().Unix()
	out2 := make([]liveCall, 0, len(parsed.Rows))
	for _, row := range parsed.Rows {
		domain := row["presence_id"]
		if i := strings.Index(domain, "@"); i >= 0 {
			domain = domain[i+1:]
		}
		if domain == "" {
			domain = row["context"]
		}
		if tenantID != nil && !allowedDomains[domain] {
			continue
		}
		created := row["created_epoch"]
		dur := 0
		if created != "" {
			if sec, err := strconv.ParseInt(created, 10, 64); err == nil {
				dur = int(now - sec)
			}
		}
		rec := false
		if v := row["record_file"]; v != "" {
			rec = true
		}
		out2 = append(out2, liveCall{
			UUID:        row["uuid"],
			Direction:   row["direction"],
			Created:    row["created"],
			DurationS:  dur,
			State:       row["callstate"],
			CIDName:     row["cid_name"],
			CIDNumber:   row["cid_num"],
			Dest:        row["dest"],
			Application: row["application"],
			ReadCodec:   row["read_codec"],
			WriteCodec:  row["write_codec"],
			Context:     row["context"],
			Domain:      domain,
			Presence:    row["presence_id"],
			Tenant:      slugByDomain[domain],
			Recording:   rec,
			BLegUUID:    row["b_uuid"],
		})
	}
	return out2, nil
}

func (s *server) tenantDomainFilter(ctx context.Context, tenantIDs []int) (map[string]bool, map[string]string, error) {
	rows, err := s.db.Query(ctx,
		`SELECT d.name, t.slug FROM directory_domains d JOIN tenants t ON t.id=d.tenant_id
		 WHERE d.tenant_id = ANY($1)`, tenantIDs)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	m, slug := map[string]bool{}, map[string]string{}
	for rows.Next() {
		var n, sl string
		if err := rows.Scan(&n, &sl); err == nil {
			m[n] = true
			slug[n] = sl
		}
	}
	return m, slug, nil
}

func (s *server) allTenantDomains(ctx context.Context) (map[string]bool, map[string]string, error) {
	rows, err := s.db.Query(ctx,
		`SELECT d.name, t.slug FROM directory_domains d JOIN tenants t ON t.id=d.tenant_id`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	m, slug := map[string]bool{}, map[string]string{}
	for rows.Next() {
		var n, sl string
		if err := rows.Scan(&n, &sl); err == nil {
			m[n] = true
			slug[n] = sl
		}
	}
	return m, slug, nil
}

func canMonitor(role string) bool {
	switch role {
	case "superadmin", "tenant_admin", "supervisor":
		return true
	}
	return false
}

// ------------------- monitor actions -------------------

type monitorReq struct {
	TargetUUID     string `json:"target_uuid"`
	SupervisorExt  string `json:"supervisor_ext"`
	Mode           string `json:"mode"` // listen|whisper|barge
}

// POST /api/tenants/:id/calls/:uuid/monitor
func (s *server) handleMonitorAction(w http.ResponseWriter, r *http.Request, tenantID int, se *session, targetUUID string) {
	if !canMonitor(se.Role) {
		writeErr(w, http.StatusForbidden, "monitor forbidden")
		return
	}
	var in monitorReq
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "bad json")
		return
	}
	if in.SupervisorExt == "" {
		writeErr(w, http.StatusBadRequest, "supervisor_ext required")
		return
	}
	if in.Mode == "" {
		in.Mode = "listen"
	}
	if in.Mode != "listen" && in.Mode != "whisper" && in.Mode != "barge" {
		writeErr(w, http.StatusBadRequest, "mode must be listen|whisper|barge")
		return
	}
	// Tenant must have monitoring_enabled.
	var monOn bool
	var concLimit int
	err := s.db.QueryRow(r.Context(),
		`SELECT monitoring_enabled, monitor_concurrent_max FROM tenants WHERE id=$1`,
		tenantID).Scan(&monOn, &concLimit)
	if err != nil {
		writeErr(w, http.StatusNotFound, "tenant not found")
		return
	}
	if !monOn {
		writeErr(w, http.StatusForbidden, "monitoring disabled for tenant")
		return
	}
	// Concurrency check.
	var liveN int
	_ = s.db.QueryRow(r.Context(),
		`SELECT count(*)::int FROM monitor_sessions
		 WHERE tenant_id=$1 AND ended_at IS NULL AND mode<>'hangup'`, tenantID).Scan(&liveN)
	if concLimit > 0 && liveN >= concLimit {
		writeErr(w, http.StatusConflict, "monitor_concurrent_limit_reached")
		return
	}
	// Target UUID must belong to this tenant.
	calls, err := s.fetchLiveCalls(r.Context(), &tenantID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	var target *liveCall
	for i := range calls {
		if calls[i].UUID == targetUUID {
			target = &calls[i]
			break
		}
	}
	if target == nil {
		writeErr(w, http.StatusNotFound, "call_not_in_tenant_or_ended")
		return
	}
	// Supervisor cannot eavesdrop their own extension.
	if strings.HasPrefix(target.Presence, in.SupervisorExt+"@") ||
		strings.HasPrefix(target.CIDNumber, in.SupervisorExt) ||
		strings.HasPrefix(target.Dest, in.SupervisorExt) {
		writeErr(w, http.StatusForbidden, "cannot monitor your own call")
		return
	}
	// Originate to supervisor extension with eavesdrop.
	// Default level: 0=listen, 1=whisper-agent (A-leg), 2=barge.
	level := 0
	switch in.Mode {
	case "whisper":
		level = 1
	case "barge":
		level = 2
	}
	// Build dialstring. We route via FS's internal profile on the ext's own
	// domain. The '&eavesdrop' built-in application takes the target uuid.
	// `eavesdrop_default_level` picks the initial mode; DTMF 1/2/3 still
	// switches modes live (FS default DTMF map).
	dialStr := fmt.Sprintf(
		`{eavesdrop_default_level=%d,eavesdrop_enable_dtmf=true,origination_caller_id_name='Monitor',origination_caller_id_number='MON'}user/%s@%s &eavesdrop(%s)`,
		level, in.SupervisorExt, target.Domain, targetUUID)
	client := newESL()
	// bgapi returns immediately; use api for a direct result but FS will
	// block up to 60s on originate. Use bgapi so the admin UI stays snappy.
	_, err = client.api("bgapi originate " + dialStr)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "esl bgapi originate: "+err.Error())
		return
	}
	// Audit row.
	var monID int64
	_ = s.db.QueryRow(r.Context(), `
		INSERT INTO monitor_sessions
		    (tenant_id, supervisor_id, supervisor_name, supervisor_ext,
		     target_uuid, target_ext, target_direction, mode, remote_addr)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9::inet)
		RETURNING id
	`, tenantID, se.UserID, se.Username, in.SupervisorExt,
		targetUUID, target.CIDNumber, target.Direction, in.Mode, clientIP(r)).Scan(&monID)
	s.auditFromSession(r, se, "monitor."+in.Mode, "call_uuid", targetUUID,
		map[string]any{"supervisor_ext": in.SupervisorExt, "target_ext": target.CIDNumber,
			"session_id": monID})
	writeJSON(w, 200, map[string]any{
		"ok":         true,
		"mode":       in.Mode,
		"level":      level,
		"session_id": monID,
		"hint":       "Supervisor's phone will ring; DTMF 1=listen, 2=whisper-agent, 3=barge during the session.",
	})
}

// POST /api/tenants/:id/calls/:uuid/hangup — admin/superadmin only.
func (s *server) handleHangupCall(w http.ResponseWriter, r *http.Request, tenantID int, se *session, targetUUID string) {
	if se.Role != "superadmin" && se.Role != "tenant_admin" {
		writeErr(w, http.StatusForbidden, "admin only")
		return
	}
	// Scope: target uuid must be in tenant.
	calls, err := s.fetchLiveCalls(r.Context(), &tenantID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	var found bool
	for _, c := range calls {
		if c.UUID == targetUUID {
			found = true
			break
		}
	}
	if !found {
		writeErr(w, http.StatusNotFound, "call_not_in_tenant_or_ended")
		return
	}
	client := newESL()
	if _, err := client.api("uuid_kill " + targetUUID); err != nil {
		writeErr(w, http.StatusInternalServerError, "esl uuid_kill: "+err.Error())
		return
	}
	_, _ = s.db.Exec(r.Context(), `
		INSERT INTO monitor_sessions
		    (tenant_id, supervisor_id, supervisor_name, target_uuid, mode, ended_at, remote_addr)
		VALUES ($1,$2,$3,$4,'hangup',NOW(),$5::inet)
	`, tenantID, se.UserID, se.Username, targetUUID, clientIP(r))
	s.auditFromSession(r, se, "monitor.hangup", "call_uuid", targetUUID, nil)
	writeJSON(w, 200, map[string]any{"ok": true})
}

// PATCH /api/tenants/:id/monitor-settings (superadmin).
func (s *server) handleMonitorSettings(w http.ResponseWriter, r *http.Request, tenantID int, se *session) {
	if se.Role != "superadmin" {
		writeErr(w, http.StatusForbidden, "superadmin only")
		return
	}
	if r.Method != http.MethodPatch {
		writeErr(w, http.StatusMethodNotAllowed, "method")
		return
	}
	var in struct {
		Enabled    *bool `json:"monitoring_enabled"`
		MaxConcurrent *int `json:"monitor_concurrent_max"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "bad json")
		return
	}
	sets := []string{}
	args := []any{}
	if in.Enabled != nil {
		args = append(args, *in.Enabled)
		sets = append(sets, fmt.Sprintf("monitoring_enabled=$%d", len(args)))
	}
	if in.MaxConcurrent != nil {
		if *in.MaxConcurrent < 0 {
			writeErr(w, http.StatusBadRequest, "max<0")
			return
		}
		args = append(args, *in.MaxConcurrent)
		sets = append(sets, fmt.Sprintf("monitor_concurrent_max=$%d", len(args)))
	}
	if len(sets) == 0 {
		writeErr(w, http.StatusBadRequest, "nothing to update")
		return
	}
	args = append(args, tenantID)
	q := "UPDATE tenants SET " + strings.Join(sets, ",") + fmt.Sprintf(" WHERE id=$%d", len(args))
	if _, err := s.db.Exec(r.Context(), q, args...); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.auditFromSession(r, se, "monitor.settings.patch", "tenant", strconv.Itoa(tenantID),
		map[string]any{"monitoring_enabled": in.Enabled, "monitor_concurrent_max": in.MaxConcurrent})
	writeJSON(w, 200, map[string]any{"ok": true})
}

// GET /api/tenants/:id/registrations-insecure
// Advisory listing for the UI: which contacts are currently registered over
// UDP/TCP (not TLS, not VPN). Used before flipping require_tls on, so the
// operator can see who would be disrupted.
func (s *server) handleInsecureRegistrations(w http.ResponseWriter, r *http.Request, tenantID int, se *session) {
	if se.Role != "superadmin" && se.Role != "tenant_admin" {
		writeErr(w, http.StatusForbidden, "forbidden")
		return
	}
	// Resolve tenant domains.
	allowed, _, err := s.tenantDomainFilter(r.Context(), []int{tenantID})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	client := newESL()
	// Read sofia registrations as JSON-style.
	out, err := client.api("show registrations as json")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "esl: "+err.Error())
		return
	}
	var parsed struct {
		Rows []map[string]string `json:"rows"`
	}
	_ = json.Unmarshal([]byte(strings.TrimSpace(out)), &parsed)
	rows := []map[string]string{}
	for _, row := range parsed.Rows {
		dom := row["realm"]
		if !allowed[dom] {
			continue
		}
		ct := row["contact"]
		if !strings.HasPrefix(ct, "sofia/") {
			// `contact` field may hold the full URI; check transport.
		}
		// Non-TLS: contact doesn't carry ;transport=tls AND network_ip
		// isn't in the VPN range.
		insecure := !strings.Contains(strings.ToLower(ct), "transport=tls") &&
			!strings.HasPrefix(row["network_ip"], "10.99.")
		if !insecure {
			continue
		}
		rows = append(rows, map[string]string{
			"user":        row["reg_user"],
			"realm":       dom,
			"contact":     ct,
			"network_ip":  row["network_ip"],
			"network_proto": row["network_port_proto"],
			"expires":     row["expires"],
		})
	}
	writeJSON(w, 200, map[string]any{"rows": rows, "count": len(rows)})
}

// ------------------- helpers -------------------

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// Ensure errors package stays referenced even when unused in a branch.
var _ = errors.New
