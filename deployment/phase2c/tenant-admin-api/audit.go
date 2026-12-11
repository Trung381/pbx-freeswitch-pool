package main

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"time"
)

// Audit is a thin JSON-backed audit log. The schema (audit_log) keeps
// detail as jsonb so we can add fields without a migration. Every write
// mutation in the API routes through writeAudit; failed logins route through
// the same table with actor_user_id NULL so an operator can see brute-force
// attempts next to successful ones.

type auditEntry struct {
	ActorUserID *int           `json:"-"`
	ActorName   string         `json:"-"`
	ActorRole   string         `json:"-"`
	TenantID    *int           `json:"-"`
	Action      string         `json:"action"`
	TargetKind  string         `json:"target_kind,omitempty"`
	TargetID    string         `json:"target_id,omitempty"`
	RemoteAddr  string         `json:"-"`
	Detail      map[string]any `json:"detail,omitempty"`
}

func (s *server) writeAudit(ctx context.Context, e auditEntry) {
	var detail []byte
	if e.Detail != nil {
		detail, _ = json.Marshal(e.Detail)
	} else {
		detail = []byte("{}")
	}
	_, err := s.db.Exec(ctx, `
		INSERT INTO audit_log (actor_user_id, actor_name, actor_role, tenant_id,
		                      action, target_kind, target_id, remote_addr, detail)
		VALUES ($1,$2,$3,$4,$5,NULLIF($6,''),NULLIF($7,''),NULLIF($8,''),$9::jsonb)
	`, e.ActorUserID, e.ActorName, e.ActorRole, e.TenantID,
		e.Action, e.TargetKind, e.TargetID, e.RemoteAddr, string(detail))
	if err != nil {
		log.Printf("audit write: %v", err)
	}
}

// auditFromSession fills the actor_* fields and remote addr from the active
// admin session, then writes the entry.
func (s *server) auditFromSession(r *http.Request, se *session, action, targetKind, targetID string, detail map[string]any) {
	if needsApply(action) {
		markDialplanDirty()
	}
	e := auditEntry{
		ActorUserID: &se.UserID,
		ActorName:   se.Username,
		ActorRole:   se.Role,
		TenantID:    se.TenantID,
		Action:      action,
		TargetKind:  targetKind,
		TargetID:    targetID,
		RemoteAddr:  r.RemoteAddr,
		Detail:      detail,
	}
	s.writeAudit(r.Context(), e)
}

// -------- /api/audit  (superadmin: all, tenant_admin: own tenant) ----------

func (s *server) handleAuditList(w http.ResponseWriter, r *http.Request) {
	se := sessionFromCtx(r)
	if se.Role != "superadmin" && se.Role != "tenant_admin" {
		writeErr(w, http.StatusForbidden, "forbidden")
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	var (
		q    string
		args []any
	)
	if se.Role == "superadmin" {
		q = `SELECT id, occurred_at, actor_name, actor_role, tenant_id,
		            action, target_kind, target_id, remote_addr, detail::text
		     FROM audit_log ORDER BY id DESC LIMIT $1`
		args = []any{limit}
	} else {
		q = `SELECT id, occurred_at, actor_name, actor_role, tenant_id,
		            action, target_kind, target_id, remote_addr, detail::text
		     FROM audit_log WHERE tenant_id = $1
		     ORDER BY id DESC LIMIT $2`
		args = []any{*se.TenantID, limit}
	}
	rows, err := s.db.Query(r.Context(), q, args...)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id int64
		var at time.Time
		var actor, role, action string
		var tid *int
		var tk, tgt, addr, detail *string
		if err := rows.Scan(&id, &at, &actor, &role, &tid, &action, &tk, &tgt, &addr, &detail); err != nil {
			continue
		}
		out = append(out, map[string]any{
			"id": id, "at": at, "actor": actor, "role": role,
			"tenant_id": tid, "action": action,
			"target_kind": tk, "target_id": tgt,
			"remote_addr": addr, "detail": detail,
		})
	}
	writeJSON(w, 200, out)
}
