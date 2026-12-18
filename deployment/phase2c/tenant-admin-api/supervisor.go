package main

// Supervisor read-only view (Phase 2d).
//
// A 'supervisor' is a tenant_users row with role='supervisor' and a
// tenant_id. It can do everything a tenant_admin can READ — the CDR, the
// dashboard, the extensions list, the audit log of its tenant — but no
// writes. The enforcement lives in roleAllowsWrite plus explicit role
// checks on every state-changing handler. The SPA also hides write buttons
// for supervisor, but the API is the source of truth.
//
// Live channels: FreeSWITCH exposes its live channel list through ESL; we
// don't open an ESL connection from here (that would couple to the
// observability refactor still in flight). Instead we approximate "live"
// from CDRs that have no answer_stamp and no end_stamp, i.e. still open —
// the Phase 2 schema already keeps those around via the webhook pipeline
// until the hangup lands. For a closer-to-realtime view in a later PR, the
// supervisor page can tap tenant_call_metrics.calls_in_flight_estimate.

func roleAllowsWrite(role string) bool {
	return role == "superadmin" || role == "tenant_admin"
}
