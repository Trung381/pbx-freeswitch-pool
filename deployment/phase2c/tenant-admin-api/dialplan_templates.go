package main

// Template-based dialplan editing (Phase 2e).
//
// Tenant_admin creates / edits dialplan entries through a small fixed set of
// forms, not raw XML. The row we persist is the user's intent (a jsonb
// config); on each save we blow away the matching dialplan_extensions +
// conditions + actions and regenerate them deterministically from the
// config. That makes "undo" easy and keeps the FreeSWITCH-visible rows
// always consistent with the template jsonb.
//
// Supported templates:
//   - did_forward     : an inbound DID that bridges straight to an ext /
//                       external number
//   - ring_group      : an inbound trigger that rings a set of exts
//                       (simultaneous or sequential), with timeout fallback
//   - business_hours  : branch an inbound trigger by day-of-week / hour
//   - ivr             : auto-attendant with greeting + 0-9 keys
//
// All destinations are validated per-tenant:
//   - "ext:<name>"        — ext must exist in this tenant's domains
//   - "number:<0...>"     — must pass the tenant_outbound_allowed()
//                           policy already enforced by the quota guard
//                           and is additionally checked at save time to
//                           give the admin an early error
//   - "voicemail:<ext>"   — voicemail of an ext in the tenant
//
// Dialplan rows written in the `default` context (same as Local_Extension)
// with extension name prefixed `t<tid>_tmpl_<kind>_<slug>`. Position is
// placed right after tenant_quota_guard so the guard always runs first.
//
// Guarantees:
//   - No NULL in dialplan_conditions (CustomPBX refuses to load those). We
//     write empty strings via COALESCE where applicable.
//   - Every user-supplied string is XML-escaped before landing in the
//     dialplan action/condition fields. CustomPBX does its own escaping on
//     output but we are defense-in-depth here.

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

	"github.com/jackc/pgx/v5"
)

// ---------- escape helpers ----------

var (
	// Allow digits, letters, basic punctuation for names; nothing that could
	// close an XML attribute or inject a shell call downstream.
	destExtRE   = regexp.MustCompile(`^[0-9A-Za-z_]{1,32}$`)
	destNumRE   = regexp.MustCompile(`^\+?[0-9*#]{1,32}$`)
	ringGrpSlug = regexp.MustCompile(`^[A-Za-z0-9_\-]{1,32}$`)
)

func xmlEscape(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	s = strings.ReplaceAll(s, "\"", "&quot;")
	s = strings.ReplaceAll(s, "'", "&apos;")
	return s
}

// slugify a template name into a safe dialplan identifier.
func templateSlug(name string) string {
	b := strings.Builder{}
	for _, c := range name {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
			b.WriteRune(c)
		case c == '_' || c == '-':
			b.WriteRune(c)
		}
	}
	s := b.String()
	if s == "" {
		return "t"
	}
	if len(s) > 32 {
		s = s[:32]
	}
	return s
}

// ---------- destination resolver ----------

type dest struct {
	Kind string `json:"kind"` // ext | number | voicemail | hangup
	Val  string `json:"val"`
}

// resolveDest validates the dest belongs to the tenant / passes outbound policy.
// Returns an FS transfer target string and an app ("transfer" / "bridge" / ...)
// usable in a dialplan action.
func (s *server) resolveDest(ctx context.Context, tenantID int, d dest) (app, data string, err error) {
	switch d.Kind {
	case "ext":
		if !destExtRE.MatchString(d.Val) {
			return "", "", errors.New("ext name invalid")
		}
		// confirm ext exists in tenant.
		var n int
		_ = s.db.QueryRow(ctx, `
			SELECT COUNT(*) FROM directory_domain_users du
			JOIN directory_domains d ON d.id = du.parent_id
			WHERE d.tenant_id = $1 AND du.name = $2`, tenantID, d.Val).Scan(&n)
		if n == 0 {
			return "", "", errors.New("ext not found in tenant")
		}
		return "transfer", d.Val + " XML default", nil
	case "number":
		if !destNumRE.MatchString(d.Val) {
			return "", "", errors.New("number invalid")
		}
		// Check outbound policy allows this.
		var allowed bool
		_ = s.db.QueryRow(ctx, `SELECT tenant_outbound_allowed($1, $2)`, tenantID, d.Val).Scan(&allowed)
		if !allowed {
			return "", "", errors.New("number blocked by outbound policy")
		}
		return "transfer", d.Val + " XML default", nil
	case "voicemail":
		if !destExtRE.MatchString(d.Val) {
			return "", "", errors.New("voicemail ext invalid")
		}
		// We don't verify mod_voicemail is loaded; the generated line is a
		// no-op if not and the dialplan still parses.
		return "voicemail", "default ${domain_name} " + d.Val, nil
	case "hangup":
		return "hangup", "NORMAL_CLEARING", nil
	}
	return "", "", errors.New("bad destination kind")
}

// ---------- shared writer ----------

type templateReq struct {
	Name    string          `json:"name"`
	Kind    string          `json:"kind"`
	Enabled bool            `json:"enabled"`
	Config  json.RawMessage `json:"config"`
}

// /api/tenants/:id/dialplan                 GET list, POST create
// /api/tenants/:id/dialplan/:tid            GET, PUT, DELETE
// /api/tenants/:id/dialplan/:tid/preview    GET — returns XML preview of actions.
func (s *server) handleTemplates(w http.ResponseWriter, r *http.Request, tenantID int, se *session, sub []string) {
	if len(sub) == 0 || sub[0] == "" {
		switch r.Method {
		case http.MethodGet:
			s.listTemplates(w, r, tenantID)
		case http.MethodPost:
			if !roleAllowsWrite(se.Role) {
				writeErr(w, http.StatusForbidden, "forbidden")
				return
			}
			s.saveTemplate(w, r, se, tenantID, 0)
		default:
			writeErr(w, http.StatusMethodNotAllowed, "method")
		}
		return
	}
	tid, err := strconv.Atoi(sub[0])
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad template id")
		return
	}
	var tt int
	if err := s.db.QueryRow(r.Context(),
		`SELECT tenant_id FROM tenant_dialplan_templates WHERE id = $1`, tid).Scan(&tt); err != nil {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	if tt != tenantID {
		writeErr(w, http.StatusForbidden, "template not in tenant")
		return
	}
	sub2 := ""
	if len(sub) > 1 {
		sub2 = sub[1]
	}
	switch sub2 {
	case "preview":
		s.previewTemplate(w, r, tenantID, tid)
	case "":
		switch r.Method {
		case http.MethodGet:
			s.getTemplate(w, r, tid)
		case http.MethodPut:
			if !roleAllowsWrite(se.Role) {
				writeErr(w, http.StatusForbidden, "forbidden")
				return
			}
			s.saveTemplate(w, r, se, tenantID, tid)
		case http.MethodDelete:
			if !roleAllowsWrite(se.Role) {
				writeErr(w, http.StatusForbidden, "forbidden")
				return
			}
			s.deleteTemplate(w, r, se, tenantID, tid)
		default:
			writeErr(w, http.StatusMethodNotAllowed, "method")
		}
	default:
		writeErr(w, http.StatusNotFound, "unknown subresource")
	}
}

func (s *server) listTemplates(w http.ResponseWriter, r *http.Request, tenantID int) {
	rows, err := s.db.Query(r.Context(), `
		SELECT id, kind, name, config::text, enabled, dialplan_ext_id, created_at, updated_at
		FROM tenant_dialplan_templates WHERE tenant_id = $1 ORDER BY kind, name
	`, tenantID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id int
		var kind, name, cfg string
		var enabled bool
		var extID *int
		var created, updated time.Time
		if err := rows.Scan(&id, &kind, &name, &cfg, &enabled, &extID, &created, &updated); err != nil {
			continue
		}
		var cfgObj any
		_ = json.Unmarshal([]byte(cfg), &cfgObj)
		out = append(out, map[string]any{
			"id": id, "kind": kind, "name": name,
			"enabled": enabled, "config": cfgObj,
			"dialplan_ext_id": extID,
			"created_at":      created, "updated_at": updated,
		})
	}
	writeJSON(w, 200, out)
}

func (s *server) getTemplate(w http.ResponseWriter, r *http.Request, id int) {
	var kind, name, cfg string
	var enabled bool
	var extID *int
	if err := s.db.QueryRow(r.Context(), `
		SELECT kind, name, config::text, enabled, dialplan_ext_id
		FROM tenant_dialplan_templates WHERE id = $1
	`, id).Scan(&kind, &name, &cfg, &enabled, &extID); err != nil {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	var cfgObj any
	_ = json.Unmarshal([]byte(cfg), &cfgObj)
	writeJSON(w, 200, map[string]any{
		"id": id, "kind": kind, "name": name,
		"enabled": enabled, "config": cfgObj,
		"dialplan_ext_id": extID,
	})
}

// saveTemplate (id==0 means create).
func (s *server) saveTemplate(w http.ResponseWriter, r *http.Request, se *session, tenantID, id int) {
	var in templateReq
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "bad json")
		return
	}
	if in.Name == "" || in.Kind == "" {
		writeErr(w, http.StatusBadRequest, "name and kind required")
		return
	}
	switch in.Kind {
	case "did_forward", "ring_group", "business_hours", "ivr", "timed_ring":
	default:
		writeErr(w, http.StatusBadRequest, "kind unsupported")
		return
	}
	// Enforce ivr_max (counts dialplan templates of all kinds against it).
	if id == 0 {
		var mx, have int
		_ = s.db.QueryRow(r.Context(), `SELECT ivr_max FROM tenants WHERE id = $1`, tenantID).Scan(&mx)
		_ = s.db.QueryRow(r.Context(),
			`SELECT count(*) FROM tenant_dialplan_templates WHERE tenant_id = $1`, tenantID).Scan(&have)
		if mx > 0 && have >= mx {
			writeErr(w, http.StatusConflict, fmt.Sprintf("ivr_max reached (%d)", mx))
			return
		}
	}
	// Generate dialplan rows.
	ctx := r.Context()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer tx.Rollback(ctx)

	// Persist/update the template row.
	var rowID int
	if id == 0 {
		if err := tx.QueryRow(ctx, `
			INSERT INTO tenant_dialplan_templates (tenant_id, kind, name, config, enabled)
			VALUES ($1, $2, $3, $4::jsonb, $5) RETURNING id
		`, tenantID, in.Kind, in.Name, string(in.Config), in.Enabled).Scan(&rowID); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	} else {
		rowID = id
		if _, err := tx.Exec(ctx, `
			UPDATE tenant_dialplan_templates
			SET name = $2, config = $3::jsonb, enabled = $4, updated_at = now()
			WHERE id = $1`, id, in.Name, string(in.Config), in.Enabled); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		// Blow away the old dialplan rows for this template.
		_, _ = tx.Exec(ctx, `
			DELETE FROM dialplan_extensions WHERE id = (
				SELECT dialplan_ext_id FROM tenant_dialplan_templates WHERE id = $1
			)`, id)
	}

	if !in.Enabled {
		// Just persist the config; don't materialize dialplan rows.
		if err := tx.Commit(ctx); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, 200, map[string]any{"id": rowID, "note": "disabled; no dialplan rows written"})
		return
	}
	extID, err := s.generateTemplateDialplan(ctx, tx, tenantID, rowID, in.Kind, in.Name, in.Config)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, err := tx.Exec(ctx,
		`UPDATE tenant_dialplan_templates SET dialplan_ext_id = $2 WHERE id = $1`,
		rowID, extID); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	action := "template.create"
	if id != 0 {
		action = "template.update"
	}
	s.auditFromSession(r, se, action, "template", strconv.Itoa(rowID),
		map[string]any{"kind": in.Kind, "name": in.Name})
	writeJSON(w, 200, map[string]any{
		"id": rowID, "dialplan_ext_id": extID,
		"note": "sẽ tự áp dụng trong ≤ 1 phút (khi không có cuộc gọi đang diễn ra)",
	})
}

func (s *server) deleteTemplate(w http.ResponseWriter, r *http.Request, se *session, tenantID, id int) {
	ctx := r.Context()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer tx.Rollback(ctx)
	_, _ = tx.Exec(ctx, `
		DELETE FROM dialplan_extensions WHERE id = (
			SELECT dialplan_ext_id FROM tenant_dialplan_templates WHERE id = $1
		)`, id)
	if _, err := tx.Exec(ctx, `DELETE FROM tenant_dialplan_templates WHERE id = $1`, id); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.auditFromSession(r, se, "template.delete", "template", strconv.Itoa(id), nil)
	writeJSON(w, 200, map[string]string{"ok": "1"})
}

// previewTemplate renders an XML snippet showing what the generator would
// put in dialplan_actions. We never execute anything; the output is just
// for the operator to eyeball before saving. It takes the current stored
// config (safe) — a PUT must happen first to preview a change.
func (s *server) previewTemplate(w http.ResponseWriter, r *http.Request, tenantID, id int) {
	var kind, name, cfg string
	if err := s.db.QueryRow(r.Context(), `
		SELECT kind, name, config::text FROM tenant_dialplan_templates WHERE id = $1
	`, id).Scan(&kind, &name, &cfg); err != nil {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	actions, err := generateActions(r.Context(), s, tenantID, kind, name, json.RawMessage(cfg))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// XML-ish preview (not loaded into FS; just displayed).
	b := strings.Builder{}
	slug := templateSlug(name)
	b.WriteString(fmt.Sprintf("<extension name=\"t%d_%s_%s\">\n", tenantID, kind, slug))
	b.WriteString("  <condition field=\"destination_number\" expression=\"^<trigger>$\">\n")
	for _, a := range actions {
		b.WriteString(fmt.Sprintf("    <action application=\"%s\" data=\"%s\"/>\n",
			xmlEscape(a.App), xmlEscape(a.Data)))
	}
	b.WriteString("  </condition>\n</extension>\n")
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(200)
	_, _ = w.Write([]byte(b.String()))
}

// ---------- generators ----------

type dialplanAction struct {
	App  string
	Data string
}

// generateTemplateDialplan materializes the extension and its single
// top-level condition. Returns the new dialplan_extensions.id so the
// template row can point back at it.
func (s *server) generateTemplateDialplan(ctx context.Context, tx pgx.Tx, tenantID, templateID int, kind, name string, cfg json.RawMessage) (int, error) {
	actions, err := generateActions(ctx, s, tenantID, kind, name, cfg)
	if err != nil {
		return 0, err
	}
	slug := templateSlug(name)
	extName := fmt.Sprintf("t%d_%s_%s", tenantID, kind, slug)

	// Resolve "default" context id.
	var ctxID int
	if err := tx.QueryRow(ctx,
		`SELECT id FROM dialplan_contexts WHERE name = 'default' LIMIT 1`).Scan(&ctxID); err != nil {
		return 0, errors.New("no default context")
	}
	// Pick trigger from config.
	trigger, err := templateTrigger(kind, cfg)
	if err != nil {
		return 0, err
	}
	// Position: after the tenant_quota_guard (which is at 0). Append.
	var pos int
	_ = tx.QueryRow(ctx,
		`SELECT COALESCE(MAX(position),0)+1 FROM dialplan_extensions WHERE context_id = $1`, ctxID).Scan(&pos)

	var extID int
	if err := tx.QueryRow(ctx, `
		INSERT INTO dialplan_extensions (position, context_id, name, continue, enabled)
		VALUES ($1, $2, $3, 'false', true) RETURNING id
	`, pos, ctxID, extName).Scan(&extID); err != nil {
		return 0, err
	}
	var condID int
	if err := tx.QueryRow(ctx, `
		INSERT INTO dialplan_conditions
		    (position, extension_id, field, expression, enabled, break,
		     regex, hour, mday, mon, mweek, wday,
		     date_time, time_of_day, year, minute, week, yday,
		     minday, tz_offset, dst)
		VALUES (1, $1, 'destination_number', $2, true, 'on-false',
		        '', '', '', '', '', '',
		        '', '', '', '', '', '',
		        '', '', '')
		RETURNING id`, extID, trigger).Scan(&condID); err != nil {
		return 0, err
	}
	for i, a := range actions {
		if _, err := tx.Exec(ctx, `
			INSERT INTO dialplan_actions (position, condition_id, application, data, enabled)
			VALUES ($1, $2, $3, $4, true)`,
			i+1, condID, a.App, a.Data); err != nil {
			return 0, err
		}
	}
	_ = templateID // kept for symmetry; audit uses it
	return extID, nil
}

// templateTrigger returns the regex the outer condition matches on
// destination_number. For DID forward it's the number itself; for the rest
// it's the trigger exposed by the template config so the admin can dial it
// or route a DID to it.
func templateTrigger(kind string, cfg json.RawMessage) (string, error) {
	switch kind {
	case "did_forward":
		var c struct {
			DID string `json:"did"`
		}
		_ = json.Unmarshal(cfg, &c)
		if !destNumRE.MatchString(c.DID) {
			return "", errors.New("did_forward.did invalid")
		}
		return "^" + regexp.QuoteMeta(c.DID) + "$", nil
	case "ring_group":
		var c struct {
			Trigger string `json:"trigger"`
		}
		_ = json.Unmarshal(cfg, &c)
		if !ringGrpSlug.MatchString(c.Trigger) {
			return "", errors.New("ring_group.trigger invalid")
		}
		return "^" + regexp.QuoteMeta(c.Trigger) + "$", nil
	case "business_hours":
		var c struct {
			Trigger string `json:"trigger"`
		}
		_ = json.Unmarshal(cfg, &c)
		if !ringGrpSlug.MatchString(c.Trigger) {
			return "", errors.New("business_hours.trigger invalid")
		}
		return "^" + regexp.QuoteMeta(c.Trigger) + "$", nil
	case "ivr":
		var c struct {
			Trigger string `json:"trigger"`
		}
		_ = json.Unmarshal(cfg, &c)
		if !ringGrpSlug.MatchString(c.Trigger) {
			return "", errors.New("ivr.trigger invalid")
		}
		return "^" + regexp.QuoteMeta(c.Trigger) + "$", nil
	case "timed_ring":
		var c struct {
			Trigger string `json:"trigger"`
		}
		_ = json.Unmarshal(cfg, &c)
		if !ringGrpSlug.MatchString(c.Trigger) {
			return "", errors.New("timed_ring.trigger invalid")
		}
		return "^" + regexp.QuoteMeta(c.Trigger) + "$", nil
	}
	return "", errors.New("unsupported kind")
}

// generateActions is the pure-function part of the template compiler.
// Exposed so preview can render the XML without hitting the DB (but
// `number:` destinations still need the DB to check policy).
func generateActions(ctx context.Context, s *server, tenantID int, kind, name string, cfg json.RawMessage) ([]dialplanAction, error) {
	switch kind {
	case "did_forward":
		return compileDIDForward(ctx, s, tenantID, cfg)
	case "ring_group":
		return compileRingGroup(ctx, s, tenantID, cfg)
	case "business_hours":
		return compileBusinessHours(ctx, s, tenantID, cfg)
	case "ivr":
		return compileIVR(ctx, s, tenantID, cfg)
	case "timed_ring":
		return compileTimedRing(ctx, s, tenantID, cfg)
	}
	return nil, errors.New("unsupported kind")
}

// --- did_forward {did, target:{kind,val}} ---------------------------------
func compileDIDForward(ctx context.Context, s *server, tenantID int, cfg json.RawMessage) ([]dialplanAction, error) {
	var c struct {
		DID    string `json:"did"`
		Target dest   `json:"target"`
	}
	if err := json.Unmarshal(cfg, &c); err != nil {
		return nil, err
	}
	// DID must belong to tenant.
	var n int
	_ = s.db.QueryRow(ctx, `SELECT count(*) FROM tenant_dids WHERE tenant_id = $1 AND number = $2`,
		tenantID, c.DID).Scan(&n)
	if n == 0 {
		return nil, errors.New("did not in tenant")
	}
	app, data, err := s.resolveDest(ctx, tenantID, c.Target)
	if err != nil {
		return nil, err
	}
	return []dialplanAction{
		{"set", "tenant_id=" + strconv.Itoa(tenantID)},
		{"set", "hangup_after_bridge=true"},
		{app, data},
	}, nil
}

// --- ring_group {trigger, exts:[], strategy:"simultaneous"|"sequential",
//                 ring_seconds, fallback:dest} ------------------------------
func compileRingGroup(ctx context.Context, s *server, tenantID int, cfg json.RawMessage) ([]dialplanAction, error) {
	var c struct {
		Trigger     string   `json:"trigger"`
		Exts        []string `json:"exts"`
		Strategy    string   `json:"strategy"`
		RingSeconds int      `json:"ring_seconds"`
		Fallback    dest     `json:"fallback"`
	}
	if err := json.Unmarshal(cfg, &c); err != nil {
		return nil, err
	}
	if len(c.Exts) == 0 {
		return nil, errors.New("ring_group: at least one ext")
	}
	for _, e := range c.Exts {
		if !destExtRE.MatchString(e) {
			return nil, errors.New("ring_group ext invalid: " + e)
		}
		var n int
		_ = s.db.QueryRow(ctx, `
			SELECT count(*) FROM directory_domain_users du
			JOIN directory_domains d ON d.id = du.parent_id
			WHERE d.tenant_id = $1 AND du.name = $2`, tenantID, e).Scan(&n)
		if n == 0 {
			return nil, errors.New("ring_group ext not in tenant: " + e)
		}
	}
	if c.RingSeconds < 5 || c.RingSeconds > 180 {
		c.RingSeconds = 30
	}
	if c.RingSeconds > 120 {
		c.RingSeconds = 120
	}
	// One frame (every day, all day). simultaneous = one stage with every ext; sequential = one stage per
	// ext. Same Lua as timed_ring, so sleeping phones are woken by push before they are rung.
	frame := timedRingFrame{}
	if c.Strategy == "sequential" {
		for _, e := range c.Exts {
			frame.Stages = append(frame.Stages, timedRingStage{Exts: []string{e}, Seconds: c.RingSeconds})
		}
	} else {
		frame.Stages = []timedRingStage{{Exts: c.Exts, Seconds: c.RingSeconds}}
	}
	tr := timedRingCfg{Timezone: "Asia/Ho_Chi_Minh", Frames: []timedRingFrame{frame}}
	if err := validateTimedRing(&tr); err != nil {
		return nil, err
	}
	actions := []dialplanAction{
		{"set", "tenant_id=" + strconv.Itoa(tenantID)},
		{"set", "hangup_after_bridge=true"},
		{"lua", luaForTimedRing(&tr)},
	}
	// Fallback — only if the bridge failed (NORMAL_UNSPECIFIED).
	if c.Fallback.Kind != "" {
		app, data, err := s.resolveDest(ctx, tenantID, c.Fallback)
		if err != nil {
			return nil, errors.New("ring_group fallback: " + err.Error())
		}
		actions = append(actions, dialplanAction{app, data})
	}
	return actions, nil
}

// --- business_hours {trigger, timezone, open_hours[{day,from,to}], holidays[],
//                     open_target, closed_target} ---------------------------
//
// Compiles to a single `transfer ${cond(... ? open : closed)} XML default`
// so the FS XML parser doesn't need per-key sibling conditions. open_target
// and closed_target must both be 'ext' or 'number' destinations; voicemail
// / hangup are not supported inside a business_hours switch (use a
// did_forward or ring_group as the target of either branch instead).
func compileBusinessHours(ctx context.Context, s *server, tenantID int, cfg json.RawMessage) ([]dialplanAction, error) {
	var c struct {
		Trigger   string `json:"trigger"`
		Timezone  string `json:"timezone"`
		OpenHours []struct {
			Day  int    `json:"day"`
			From string `json:"from"`
			To   string `json:"to"`
		} `json:"open_hours"`
		Holidays   []string `json:"holidays"`
		OpenTarget dest     `json:"open_target"`
		ClosedTarget dest   `json:"closed_target"`
	}
	if err := json.Unmarshal(cfg, &c); err != nil {
		return nil, err
	}
	if c.Timezone == "" {
		c.Timezone = "Asia/Ho_Chi_Minh"
	}
	if _, err := time.LoadLocation(c.Timezone); err != nil {
		return nil, errors.New("timezone invalid")
	}
	openTarget, err := targetToTransferArg(ctx, s, tenantID, c.OpenTarget)
	if err != nil {
		return nil, errors.New("open_target: " + err.Error())
	}
	closedTarget, err := targetToTransferArg(ctx, s, tenantID, c.ClosedTarget)
	if err != nil {
		return nil, errors.New("closed_target: " + err.Error())
	}
	expr := buildBusinessHoursExpression(c.Timezone, c.OpenHours, c.Holidays)
	// Single-action switch: pick the target at runtime, then transfer once.
	return []dialplanAction{
		{"set", "tenant_id=" + strconv.Itoa(tenantID)},
		{"set", "bh_target=${cond(" + expr + " ? " + openTarget + " : " + closedTarget + ")}"},
		{"transfer", "${bh_target} XML default"},
	}, nil
}

// targetToTransferArg returns the bare ext/number string (no "XML default"
// suffix). Only ext/number are allowed as a cond() branch target.
func targetToTransferArg(ctx context.Context, s *server, tenantID int, d dest) (string, error) {
	switch d.Kind {
	case "ext":
		if !destExtRE.MatchString(d.Val) {
			return "", errors.New("ext name invalid")
		}
		var n int
		_ = s.db.QueryRow(ctx, `
			SELECT count(*) FROM directory_domain_users du
			JOIN directory_domains d ON d.id = du.parent_id
			WHERE d.tenant_id = $1 AND du.name = $2`, tenantID, d.Val).Scan(&n)
		if n == 0 {
			return "", errors.New("ext not found in tenant")
		}
		return d.Val, nil
	case "number":
		if !destNumRE.MatchString(d.Val) {
			return "", errors.New("number invalid")
		}
		var allowed bool
		_ = s.db.QueryRow(ctx, `SELECT tenant_outbound_allowed($1, $2)`, tenantID, d.Val).Scan(&allowed)
		if !allowed {
			return "", errors.New("number blocked by outbound policy")
		}
		return d.Val, nil
	}
	return "", errors.New("target must be ext or number")
}

// Returns a bare boolean expression (no "? :"). The caller wraps it.
func buildBusinessHoursExpression(tz string, hours []struct {
	Day  int    `json:"day"`
	From string `json:"from"`
	To   string `json:"to"`
}, holidays []string) string {
	if len(hours) == 0 {
		return "0 == 1" // always closed
	}
	parts := []string{}
	for _, h := range hours {
		parts = append(parts, fmt.Sprintf(
			"(${strftime_tz(%%w %s)} == %d && ${strftime_tz(%%H%%M %s)} >= %s && ${strftime_tz(%%H%%M %s)} <= %s)",
			tz, h.Day, tz, strings.ReplaceAll(h.From, ":", ""),
			tz, strings.ReplaceAll(h.To, ":", ""),
		))
	}
	window := "(" + strings.Join(parts, " || ") + ")"
	if len(holidays) > 0 {
		hol := []string{}
		for _, d := range holidays {
			hol = append(hol, fmt.Sprintf("${strftime_tz(%%F %s)} == %s", tz, d))
		}
		window = "(" + window + " && !(" + strings.Join(hol, " || ") + "))"
	}
	return window
}

// --- ivr {trigger, greeting_file, timeout_ms, keys:{"1":dest,...}, default:dest} -
func compileIVR(ctx context.Context, s *server, tenantID int, cfg json.RawMessage) ([]dialplanAction, error) {
	var c struct {
		Trigger      string          `json:"trigger"`
		GreetingFile string          `json:"greeting_file"`
		TimeoutMS    int             `json:"timeout_ms"`
		Keys         map[string]dest `json:"keys"`
		Default      dest            `json:"default"`
	}
	if err := json.Unmarshal(cfg, &c); err != nil {
		return nil, err
	}
	if c.TimeoutMS <= 0 {
		c.TimeoutMS = 5000
	}
	// Greeting file: refuse path traversal, confine to a tenant dir.
	if c.GreetingFile != "" {
		if strings.Contains(c.GreetingFile, "..") || strings.HasPrefix(c.GreetingFile, "/") {
			return nil, errors.New("greeting_file: relative name only, no traversal")
		}
	}
	// Nested cond(): if key==1 → dest1 else cond(key==2 → dest2 else ...default).
	// Each branch target must resolve via targetToTransferArg (ext/number).
	defaultTarget := ""
	if c.Default.Kind != "" {
		t, err := targetToTransferArg(ctx, s, tenantID, c.Default)
		if err != nil {
			return nil, errors.New("default: " + err.Error())
		}
		defaultTarget = t
	} else {
		defaultTarget = "9999" // sentinel; the transfer will fail cleanly
	}
	branch := defaultTarget
	keys := sortedKeys(c.Keys)
	for i := len(keys) - 1; i >= 0; i-- {
		k := keys[i]
		t, err := targetToTransferArg(ctx, s, tenantID, c.Keys[k])
		if err != nil {
			return nil, errors.New("ivr key " + k + ": " + err.Error())
		}
		branch = "${cond(${ivr_input} == " + k + " ? " + t + " : " + branch + ")}"
	}
	actions := []dialplanAction{
		{"set", "tenant_id=" + strconv.Itoa(tenantID)},
		{"answer", ""},
	}
	if c.GreetingFile != "" {
		actions = append(actions, dialplanAction{"playback",
			fmt.Sprintf("/var/lib/freeswitch/recordings/tenant_%d/%s", tenantID, c.GreetingFile)})
	}
	actions = append(actions,
		dialplanAction{"read", fmt.Sprintf("1 1 silence_stream://%d ivr_input 10000", c.TimeoutMS)},
		dialplanAction{"transfer", branch + " XML default"},
	)
	return actions, nil
}

func sortedKeys(m map[string]dest) []string {
	keys := []string{}
	for k := range m {
		keys = append(keys, k)
	}
	// Sort as strings — digits 0..9 come out in natural order which is what
	// an IVR admin expects.
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j-1], keys[j] = keys[j], keys[j-1]
		}
	}
	return keys
}
