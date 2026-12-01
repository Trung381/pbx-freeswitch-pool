# Phase 2c — tenant admin (RBAC + management + usage)

Adds the *people-facing* half of multi-tenancy on top of the Phase 2 schema:

| Deliverable | Where |
|---|---|
| Schema: `tenant_users`, `tenant_sessions`, `tenant_dids`, `tenant_usage_daily` | `deployment/phase2c/05_tenant_admin.sql` |
| Dialplan quota guard (pre-bridge `tenant_can_place_call`) | `deployment/phase2c/06_quota_guard.sql` |
| Go HTTP API + embedded Alpine.js SPA | `deployment/phase2c/tenant-admin-api/` |
| nginx bridge to Grafana with auth.proxy | `deployment/phase2c/nginx.conf` |
| Compose overlay wiring everything together | `docker-compose.phase2c.yml` |

## Deploy

```bash
# First boot — expose an initial password to the API; it creates one
# superadmin and refuses after that until you rotate it.
export INITIAL_SUPERADMIN_PASSWORD='change-me-first'

docker compose \
    -f docker-compose.yml \
    -f docker-compose.opensips.yml \
    -f docker-compose.multitenant.yml \
    -f docker-compose.phase2c.yml \
    up -d
```

`phase2c-init` applies the two SQL files, `tenant-admin-api` boots on `:8088`
inside the compose network, and `tenant-admin-proxy` (nginx) publishes the SPA
+ Grafana surface on `:8089` on the host — put TLS in front of it via the
existing td1.tekomi.vn reverse proxy.

Open https://pbx-admin.td1.tekomi.vn/, log in as `superadmin` with the
password you set via `INITIAL_SUPERADMIN_PASSWORD`, change it from the UI, then
remove `INITIAL_SUPERADMIN_PASSWORD` from the compose env and redeploy.

## Roles

| Role           | Sees        | Can do                                              |
|----------------|-------------|-----------------------------------------------------|
| `superadmin`   | every tenant | CRUD tenants, CRUD admin users, assign DIDs, read any CDR / usage / webhook log |
| `tenant_admin` | own tenant  | Edit webhook URL/secret/events, trigger test webhook, read own CDR / extensions / DIDs / usage, download CSV |

Enforcement is in the handler (`tenantScope` + `handleTenantsItem`), not in
the SPA. The SPA only hides what the API will refuse.

## Quota enforcement

`06_quota_guard.sql` inserts a `tenant_quota_guard` extension at position 0 of
the `default` context. Each outbound call:

1. `set tenant_id=<resolved from directory_domains.name OR tenant_dids.number>`
2. `set tenant_may_call=<tenant_can_place_call(tenant_id)>` (bool text 't'/'f')
3. If `tenant_may_call = 'f'` → `respond 503` + `hangup CALL_REJECTED`.

Zero in any plan column (`plan_minutes_quota`, `plan_calls_max`,
`plan_extensions_max`, `concurrent_max`) means "unlimited"; the default tenant
keeps all zeros so existing calls are not affected.

The guard is `continue="true"` and fails open when the tenant cannot be
resolved, so a misconfigured domain cannot black-hole traffic.

Restart `custompbx-host` after running the migration so the dialplan cache
picks up the new rows.

## Grafana per-tenant

The existing `grafana-tenant-dashboard.json` (shipped by Phase 2) has a
`tenant` template variable fed from the `pg_tenant_calls_calls_total` series'
`slug` label. The SPA embeds the dashboard via `/grafana/?var-tenant=<slug>`
so every panel row-filters on the viewer's tenant.

Access is gated by nginx `auth_request` against the SPA session (`/api/me`
returns `X-Auth-User`, `X-Auth-Role`, `X-Auth-Tenant`) — Grafana is reachable
only through `pbx-admin.<domain>/grafana/`. The Grafana container itself is
not published to the host.

## REST surface

```
POST   /api/login                  {username, password} -> session cookie
POST   /api/logout
GET    /api/me

GET    /api/tenants                [role-filtered]
POST   /api/tenants                [superadmin]
GET    /api/tenants/:id
PUT    /api/tenants/:id            [superadmin]
DELETE /api/tenants/:id            [superadmin, soft-archives]
GET    /api/tenants/:id/cdr
GET    /api/tenants/:id/extensions
GET    /api/tenants/:id/dids
POST   /api/tenants/:id/dids       [superadmin]
GET    /api/tenants/:id/usage?days=30
GET    /api/tenants/:id/webhook
PUT    /api/tenants/:id/webhook
POST   /api/tenants/:id/webhook/test
GET    /api/tenants/:id/webhook/log

GET    /api/users                  [superadmin]
POST   /api/users                  [superadmin]
GET    /api/dids
```

## Deferred for follow-up PRs

- Change-password endpoint / UI (today the operator edits `password_hash`
  directly or recreates the user).
- Audit log of admin actions (tenant edits, webhook URL changes, user
  creation).
- Resource-level RBAC inside the SPA's Extensions / Dialplan page — the
  existing `src/cweb-app` already owns those and lives on the WIP branch;
  we intentionally haven't touched them here.
- OpenSIPS-side concurrent-cap enforcement for inbound legs (today we enforce
  outbound-only via the dialplan guard; inbound to a suspended tenant lands
  on the FS dialplan and gets 503'd from there).
- Live WS push of usage counters to the SPA (today the dashboard polls on
  demand).

## Tests

```
cd deployment/phase2c/tenant-admin-api
go test ./...
```
