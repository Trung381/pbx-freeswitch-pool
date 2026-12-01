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
## Phase 2d — admin user mgmt, extension CRUD, dashboard, end-user portal

Phase 2d adds the people-and-numbers side of multi-tenancy on top of Phase 2c:

| Deliverable | Where |
|---|---|
| Schema: `audit_log`, `ext_portal_state`, lockout columns, hangup-cause rollup | `deployment/phase2c/07_phase2d.sql` |
| Change-own + reset admin passwords, enable/disable/delete, brute-force lockout | `tenant-admin-api/admin_users.go` |
| Audit log viewer + writer (every write + logins) | `tenant-admin-api/audit.go` |
| Extension CRUD, SIP password reset, caller-id, outbound DID, DID→ext inbound dialplan | `tenant-admin-api/extensions.go` |
| Rich dashboard (date range, hourly, hangup cause, top ext, quota %, Chart.js) | `tenant-admin-api/dashboard.go` |
| End-user portal (login by ext@domain + SIP password, CDR, DND, CFWD, caller-id pick, change SIP password) | `tenant-admin-api/portal.go` |
| Role matrix helper + protected-ext check | `tenant-admin-api/supervisor.go` |
| Expanded Alpine SPA + Chart.js (same file, admin + portal dual-mode) | `tenant-admin-api/web/index.html` |
| Go unit tests: role write gate, protected ext, pwd generator, date range | `tenant-admin-api/main_test.go` |

### Roles (enforced in BE)

| Role           | Sees                                            | May write                                                    |
|----------------|-------------------------------------------------|--------------------------------------------------------------|
| `superadmin`   | every tenant, every user                        | tenants, DIDs, dialplan inbound, admin users (any)           |
| `tenant_admin` | own tenant only                                 | extensions, webhook, assign DID, admin users within tenant   |
| `supervisor`   | own tenant only, read-only                      | — (reads dashboard / CDR / audit of own tenant)              |
| `user`         | own extension only (via `/portal/`)             | own DND/CFWD/outbound CLI, own SIP password                  |

Cross-tenant access from `tenant_admin` and `supervisor` is blocked with 403 in
`handleTenantsItem`/`adminUserCheckScope`, regardless of what the SPA renders.
The SPA only hides what the API would refuse.

### Login lockout

Admin login: 5 failed attempts → lock for 15 min, cleared on a successful
login or a password reset. Portal login: same ladder but tracked per ext in
`ext_portal_state`.

### Extension lifecycle

- Create: writes `directory_domain_users` + `directory_domain_user_parameters.password` +
  `directory_domain_user_variables.user_context=default` + `ext_portal_state`.
  Response includes the freshly-generated SIP password — shown ONCE.
- Update: description, caller-id, outbound DID (preferred CLI), enabled, plus
  DND / call-forward via the same endpoint.
- Reset password: writes a fresh random 16-char password; miPhone / device must
  re-register.
- Delete: cascades the portal state, parameters and variables. Default-tenant
  extensions `1001`-`1004`, `1098`, `1099` are refused (409).
- plan_extensions_max quota enforced on create (0 = unlimited).

After any create/update/delete, FreeSWITCH only picks it up at the next
directory cache reload — the API response carries a reminder to run
`docker restart custompbx-host` at a safe time.

### DID → Extension inbound

`POST /api/tenants/:id/dids/:did_id/assign {"to_ext": "1099"}` creates (or
replaces) an `inbound_<DID>` extension in the `public` context that transfers
to the target ext — same shape as the hand-written `inbound_02899962638`.

### Audit log

Every write mutation and every login (success / fail / locked / unknown user)
writes a row. Superadmin sees the whole table; tenant_admin sees only their
tenant. Details (role, old value, etc.) live in a jsonb column.

### End-user portal

`https://td1.tekomi.vn/pbx-admin/portal/` — a self-contained Alpine page that
authenticates against the ext's SIP password (`directory_domain_user_parameters
.name='password'`). First successful login seeds a shadow `tenant_users` row
with `role='user'` and a session cookie (`tadm_portal_sid`) distinct from the
admin cookie (`tadm_sid`). Portal cookies cannot reach admin endpoints and
vice versa.

Portal pages: call history, settings (DND / call forward / outbound caller-id
picker), internal directory, change SIP password. A user whose stored
password is `1234`, `0000` or equal to their own ext name is seeded with
`must_change_password=true` and the SPA forces the password-change screen.

### Dashboard

`GET /api/tenants/:id/dashboard?days=<today|7|30|90|all>` (tenant_admin pinned
to own tenant) and `GET /api/dashboard?days=…` (superadmin, global view)
return in one round-trip: totals, ASR, in-flight calls, hourly / daily /
hangup-cause / top-ext breakdowns, quota %. The SPA renders them with
Chart.js 4.4.3 (cdnjs, pinned version).

A `noise` block shows up for superadmin when there are PSTN-scanner traffic
hits on the default tenant (`NO_ROUTE_DESTINATION` at tenant_id=1) — the
parent session flagged that this was swamping the real numbers.

### Not shipped in Phase 2d (follow-up PRs)

- Supervisor live-channels view against FS ESL (`show channels`) — the
  observability refactor on `main` already touches ESL, so we leave it there.
- Listen / whisper / barge for supervisor.
- Resource-level RBAC inside the legacy Angular `src/cweb-app`.
- `/cweb/` lock-down (the parent-session tag `G` task). We did not touch
  nginx for `/cweb/`: locking it safely requires auth_request wiring around
  the websocket + custompbx API surface, and a bad config would break the
  running miPhone registrations and the parent's active observability work.
  Documented here as deferred; recommended approach is an nginx `auth_request`
  against `/pbx-admin/api/me` (restricted to `role=superadmin`) in a second PR
  with its own rollback drill.
- Live WS push of usage counters — the dashboard polls on demand.

### Tests

```
cd deployment/phase2c/tenant-admin-api
docker run --rm --network=host -v $PWD:/src -w /src golang:1.22-alpine \
    sh -c 'go mod tidy && go test ./... && go vet ./...'
```

### Build & deploy on the VPS

Build must use `--network=host` because the default bridge can't reach
`proxy.golang.org`:

```
docker build --network=host -t tenant-admin-api:phase2d \
    deployment/phase2c/tenant-admin-api
docker stop tenant-admin-api && docker rm tenant-admin-api
docker run -d --name tenant-admin-api --restart always \
    --network local_network -p 127.0.0.1:8088:8088 \
    -e DATABASE_URL='postgres://custompbx:custompbx@postgres-host:5432/custompbx?sslmode=disable' \
    tenant-admin-api:phase2d
```

nginx config on `/pbx-admin/` already proxies to `127.0.0.1:8088` with the
login rate-limit; nothing to change in nginx for Phase 2d.
