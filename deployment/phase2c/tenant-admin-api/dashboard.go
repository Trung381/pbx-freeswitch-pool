package main

// Rich dashboard queries (Phase 2d).
//
// The SPA posts a date range + an optional tenant_id (ignored when the
// caller is tenant_admin, because the session pin wins). We return several
// aggregates in a single round-trip so Chart.js can render without chaining
// XHRs. Noise filter: unknown-tenant calls (tenant_id resolves to default by
// the fail-open guard but never actually "belonged" to the default tenant)
// are reported in a `noise` bucket that only superadmin sees.
//
// Tenant_admin: all queries are forced to its tenant_id.

import (
	"errors"
	"net/http"
	"strconv"
	"time"
)

type dashResp struct {
	Range struct {
		From string `json:"from"`
		To   string `json:"to"`
	} `json:"range"`
	Totals struct {
		Calls        int     `json:"calls"`
		Inbound      int     `json:"inbound"`
		Outbound     int     `json:"outbound"`
		Answered     int     `json:"answered"`
		Minutes      float64 `json:"minutes"`
		ASR          float64 `json:"asr"`
		InFlight     int     `json:"in_flight"`
		PeakConcur   int     `json:"peak_concurrent"`
	} `json:"totals"`
	Quota struct {
		PlanMinutes    int     `json:"plan_minutes_quota"`
		MinutesUsed    float64 `json:"minutes_used"`
		MinutesPct     float64 `json:"minutes_pct"`
		PlanCalls      int     `json:"plan_calls_max"`
		CallsUsed      int     `json:"calls_used"`
		CallsPct       float64 `json:"calls_pct"`
		PlanExtensions int     `json:"plan_extensions_max"`
		ExtensionsUsed int     `json:"extensions_used"`
		ExtensionsPct  float64 `json:"extensions_pct"`
	} `json:"quota"`
	ByDay     []map[string]any `json:"by_day"`
	ByHour    []map[string]any `json:"by_hour"`
	ByHangup  []map[string]any `json:"by_hangup"`
	TopExts   []map[string]any `json:"top_exts"`
	Noise     *noiseStats      `json:"noise,omitempty"` // superadmin only
}

type noiseStats struct {
	Calls    int     `json:"calls"`
	Answered int     `json:"answered"`
	Minutes  float64 `json:"minutes"`
	Note     string  `json:"note"`
}

func parseRange(r *http.Request) (time.Time, time.Time, error) {
	// days=7|30|today|all, or from=YYYY-MM-DD & to=YYYY-MM-DD.
	q := r.URL.Query()
	loc := time.Now().UTC()
	end := loc
	if to := q.Get("to"); to != "" {
		t, err := time.Parse("2006-01-02", to)
		if err == nil {
			end = t.Add(24 * time.Hour)
		}
	}
	start := end.Add(-30 * 24 * time.Hour)
	if from := q.Get("from"); from != "" {
		t, err := time.Parse("2006-01-02", from)
		if err == nil {
			start = t
		}
	} else if d := q.Get("days"); d != "" {
		switch d {
		case "today":
			start = time.Now().UTC().Truncate(24 * time.Hour)
			end = start.Add(24 * time.Hour)
		case "all":
			start = time.Time{}
		default:
			n, err := strconv.Atoi(d)
			if err == nil && n > 0 && n <= 365 {
				start = end.Add(-time.Duration(n) * 24 * time.Hour)
			}
		}
	}
	if start.IsZero() {
		start = time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	if end.Before(start) {
		return time.Time{}, time.Time{}, errors.New("end before start")
	}
	return start, end, nil
}

// /api/tenants/:id/dashboard (or /api/dashboard for superadmin global view).
func (s *server) tenantDashboard(w http.ResponseWriter, r *http.Request, tenantID int, superadminGlobal bool) {
	from, to, err := parseRange(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx := r.Context()
	var where string
	var args []any
	if superadminGlobal {
		where = `WHERE start_stamp >= $1 AND start_stamp < $2`
		args = []any{from, to}
	} else {
		where = `WHERE tenant_id = $3 AND start_stamp >= $1 AND start_stamp < $2`
		args = []any{from, to, tenantID}
	}
	var out dashResp
	out.Range.From = from.Format(time.RFC3339)
	out.Range.To = to.Format(time.RFC3339)

	// Totals.
	if err := s.db.QueryRow(ctx, `
		SELECT COUNT(*),
		       COUNT(*) FILTER (WHERE cdr_direction_of(destination_number) = 'inbound'),
		       COUNT(*) FILTER (WHERE cdr_direction_of(destination_number) = 'outbound'),
		       COUNT(*) FILTER (WHERE answer_stamp IS NOT NULL),
		       COALESCE(SUM(duration),0)::float8 / 60.0
		FROM cdr `+where, args...).Scan(
		&out.Totals.Calls, &out.Totals.Inbound, &out.Totals.Outbound,
		&out.Totals.Answered, &out.Totals.Minutes); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if out.Totals.Calls > 0 {
		out.Totals.ASR = float64(out.Totals.Answered) / float64(out.Totals.Calls) * 100
	}

	// Current in-flight + peak concurrent (today only).
	if !superadminGlobal {
		_ = s.db.QueryRow(ctx, `
			SELECT COALESCE(calls_in_flight_estimate,0)::int
			FROM tenant_call_metrics WHERE id = $1`, tenantID).Scan(&out.Totals.InFlight)
	}

	// Quota%.
	if !superadminGlobal {
		var minUsedToday float64
		var callsUsed int
		var concurrentUsed int
		_ = s.db.QueryRow(ctx, `
			SELECT COALESCE(minutes_today,0)::float8, COALESCE(calls_today,0)::int,
			       COALESCE(calls_in_flight_estimate,0)::int
			FROM tenant_call_metrics WHERE id = $1`, tenantID).Scan(&minUsedToday, &callsUsed, &concurrentUsed)
		_ = s.db.QueryRow(ctx, `
			SELECT plan_minutes_quota, plan_calls_max, plan_extensions_max
			FROM tenants WHERE id = $1`, tenantID).Scan(
			&out.Quota.PlanMinutes, &out.Quota.PlanCalls, &out.Quota.PlanExtensions)
		_ = s.db.QueryRow(ctx, `
			SELECT count(*)::int FROM directory_domain_users du
			JOIN directory_domains d ON d.id = du.parent_id
			WHERE d.tenant_id = $1`, tenantID).Scan(&out.Quota.ExtensionsUsed)
		out.Quota.MinutesUsed = minUsedToday
		out.Quota.CallsUsed = callsUsed
		if out.Quota.PlanMinutes > 0 {
			out.Quota.MinutesPct = out.Quota.MinutesUsed / float64(out.Quota.PlanMinutes) * 100
		}
		if out.Quota.PlanCalls > 0 {
			out.Quota.CallsPct = float64(out.Quota.CallsUsed) / float64(out.Quota.PlanCalls) * 100
		}
		if out.Quota.PlanExtensions > 0 {
			out.Quota.ExtensionsPct = float64(out.Quota.ExtensionsUsed) / float64(out.Quota.PlanExtensions) * 100
		}
	}

	// By day.
	rows, err := s.db.Query(ctx, `
		SELECT date_trunc('day', start_stamp)::date, COUNT(*),
		       COUNT(*) FILTER (WHERE answer_stamp IS NOT NULL),
		       COALESCE(SUM(duration),0)::float8/60.0
		FROM cdr `+where+` GROUP BY 1 ORDER BY 1`, args...)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var day time.Time
			var calls, ans int
			var mins float64
			if err := rows.Scan(&day, &calls, &ans, &mins); err == nil {
				out.ByDay = append(out.ByDay, map[string]any{
					"day": day.Format("2006-01-02"), "calls": calls,
					"answered": ans, "minutes": mins,
				})
			}
		}
	}
	// By hour-of-day.
	rows2, err := s.db.Query(ctx, `
		SELECT EXTRACT(HOUR FROM start_stamp)::int, COUNT(*),
		       COUNT(*) FILTER (WHERE answer_stamp IS NOT NULL)
		FROM cdr `+where+` GROUP BY 1 ORDER BY 1`, args...)
	if err == nil {
		defer rows2.Close()
		for rows2.Next() {
			var h, c, ans int
			if err := rows2.Scan(&h, &c, &ans); err == nil {
				out.ByHour = append(out.ByHour, map[string]any{
					"hour": h, "calls": c, "answered": ans,
				})
			}
		}
	}
	// By hangup cause.
	rows3, err := s.db.Query(ctx, `
		SELECT hangup_cause, COUNT(*)
		FROM cdr `+where+`
		GROUP BY hangup_cause ORDER BY 2 DESC LIMIT 20`, args...)
	if err == nil {
		defer rows3.Close()
		for rows3.Next() {
			var cause string
			var c int
			if err := rows3.Scan(&cause, &c); err == nil {
				out.ByHangup = append(out.ByHangup, map[string]any{
					"cause": cause, "calls": c,
				})
			}
		}
	}
	// Top extensions.
	var topQ string
	var topArgs []any
	if superadminGlobal {
		topQ = `SELECT caller_id_number, COUNT(*),
		               COALESCE(SUM(duration),0)/60 FROM cdr
		        WHERE start_stamp >= $1 AND start_stamp < $2
		          AND caller_id_number IS NOT NULL
		          AND caller_id_number ~ '^[0-9]{3,5}$'
		        GROUP BY 1 ORDER BY 2 DESC LIMIT 10`
		topArgs = []any{from, to}
	} else {
		topQ = `SELECT caller_id_number, COUNT(*),
		               COALESCE(SUM(duration),0)/60 FROM cdr
		        WHERE tenant_id = $3 AND start_stamp >= $1 AND start_stamp < $2
		          AND caller_id_number IS NOT NULL
		          AND caller_id_number ~ '^[0-9]{3,5}$'
		        GROUP BY 1 ORDER BY 2 DESC LIMIT 10`
		topArgs = []any{from, to, tenantID}
	}
	rows4, err := s.db.Query(ctx, topQ, topArgs...)
	if err == nil {
		defer rows4.Close()
		for rows4.Next() {
			var ext string
			var calls, mins int
			if err := rows4.Scan(&ext, &calls, &mins); err == nil {
				out.TopExts = append(out.TopExts, map[string]any{
					"ext": ext, "calls": calls, "minutes": mins,
				})
			}
		}
	}

	// Noise bucket — only shown to superadmin. Signals: NO_ROUTE_DESTINATION
	// on the default tenant (fail-open guard binds unmapped domains there).
	if superadminGlobal || (tenantID == 1) {
		var noise noiseStats
		if err := s.db.QueryRow(ctx, `
			SELECT COUNT(*), COUNT(*) FILTER (WHERE answer_stamp IS NOT NULL),
			       COALESCE(SUM(duration),0)::float8/60.0
			FROM cdr
			WHERE start_stamp >= $1 AND start_stamp < $2
			  AND tenant_id = 1 AND hangup_cause = 'NO_ROUTE_DESTINATION'
		`, from, to).Scan(&noise.Calls, &noise.Answered, &noise.Minutes); err == nil && noise.Calls > 0 {
			noise.Note = "default-tenant NO_ROUTE_DESTINATION — probable PSTN scanner traffic, excluded from tenant totals when filterable"
			out.Noise = &noise
		}
	}
	writeJSON(w, 200, out)
}
