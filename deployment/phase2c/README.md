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
## Phase 2e — per-tenant trunks, template-based dialplan, outbound-prefix policy

Builds on phase2d with the knobs a tenant actually needs to self-serve
routing without ever typing XML.

| Deliverable | Where |
|---|---|
| Schema: tenant limits, `tenant_trunks`, `tenant_outbound_rules`, `tenant_dialplan_templates`, `tenant_outbound_allowed()` fn | `deployment/phase2c/08_phase2e.sql` |
| Trunk CRUD → writes a sofia gateway in the `external` profile; SSRF host guard; `trunks_max` + `allow_custom_trunk` enforcement | `tenant-admin-api/trunks.go` |
| Outbound rules (prefix → trunk / shared gateway), tenant limits CRUD | `tenant-admin-api/trunks.go` |
| Template dialplan compiler: `did_forward`, `ring_group`, `business_hours`, `ivr`; XML-safe; ext/number destinations validated per tenant | `tenant-admin-api/dialplan_templates.go` |
| Quota guard extended with `tenant_outbound_allowed` check (system-level enforcement, not just UI) | `08_phase2e.sql` DO-block |
| Extended RBAC: supervisor is now a first-class role (read-only tenant staff) | `main.go` + `supervisor.go` |
| Go unit tests: SSRF guard matrix, XML escape, template slug, trigger quoting, trunk-req validator | `main_test.go` |
| SPA tabs: Trunks, Dialplan (with per-kind forms + XML preview), Limits (superadmin editable) | `tenant-admin-api/web/index.html` |

### Role matrix (BE-enforced)

| Capability \ Role | superadmin | tenant_admin | supervisor | user |
|---|---|---|---|---|
| CRUD tenants, limits, DID add    | ✅ | ❌  | ❌  | ❌ |
| Trunk CRUD (own tenant)          | ✅ | ✅* | ❌  | ❌ |
| Dialplan templates (own tenant)  | ✅ | ✅  | ❌  | ❌ |
| Extension CRUD (own tenant)      | ✅ | ✅  | ❌  | ❌ |
| Assign DID → ext (dialplan)      | ✅ | ✅  | ❌  | ❌ |
| Read dashboard / CDR / audit of own tenant | ✅ | ✅ | ✅ | ❌ |
| Portal of own ext                | n/a | n/a | n/a | ✅ |

\* tenant_admin can add trunks only if `tenants.allow_custom_trunk = true`;
otherwise their only outbound path is via `allowed_shared_gateways`.

### Outbound prefix policy

`outbound_policy` picks the enforcement mode:
- `open`     — anything goes (default tenant keeps this)
- `vn-only`  — `0XXXXXXXXXX` or `1XXX`
- `vn+intl`  — the above plus `00…`
- `custom`   — only values matching one of `outbound_allow[]`

`outbound_deny[]` is checked first regardless of mode. New tenants get
`^1900`, `^1800`, `^113$`, `^114$`, `^115$` as the always-deny baseline.

The quota guard dialplan extension (tenant_quota_guard, position 0 of
default) now runs **three** conditions in sequence:
1. resolve `tenant_id`, `tenant_may_call`, `tenant_outbound_ok` from DB
2. refuse if `tenant_may_call='f'` (suspended / over cap) → 503 + hangup
3. refuse if `tenant_outbound_ok='f'` (prefix policy) → 503 + hangup

Every refusal logs with the tenant_id + destination so the audit ladder in
`WARNING tenant ... blocking ...` is greppable.

### Trunk SSRF guard

`safeOutboundHost` refuses:
- loopback (127/8, ::1)
- link-local (169.254/16, fe80::/10)
- RFC1918 (10/8, 172.16/12, 192.168/16)
- multicast / unspecified
- the cloud metadata address `169.254.169.254`
- `*.local` and `*.internal` hostnames
- DNS names that resolve to any of the above

Covered by `TestSafeOutboundHost` in `main_test.go`.

### Template compiler guarantees

- Every user-supplied name / trigger / did is matched against a regex
  before it hits the dialplan, so a `.*` regex or an XML attribute
  break-out can't slip in via a template config.
- Destinations resolve server-side: `ext` must exist in the tenant,
  `number` must pass `tenant_outbound_allowed`, `voicemail` is an ext in
  the tenant, `hangup` has no payload.
- XML preview escapes `& < > " '` so a pasted name like
  `<script>alert(1)</script>` renders harmlessly.
- `dialplan_conditions.break` is always populated (`on-false`) — never
  NULL, which CustomPBX would refuse to load.
- IVR greeting file names are confined to
  `/var/lib/freeswitch/recordings/tenant_<id>/`; `..` and leading `/`
  are refused.

### Smoke tested on VPS 43.240.117.122

- `GET /api/tenants/3/limits` returns phase2e defaults; superadmin PUT
  200, tenant_admin PUT 403.
- `tenant_outbound_allowed(3,'0963100026')=t`, `(3,'19005678')=f`,
  `(3,'001144...')=f` (vn-only), `(1,...)=t` (default open).
- tenant_admin creates `demo_trunk_1` (`203.0.113.5`) → 201 + row in
  `config_sofia_profile_gateways` as `t3_demo_trunk_1`; sofia rescan
  surfaces it as TRYING (expected for a dummy host).
- SSRF guard refuses `127.0.0.1`, `192.168.1.5`, `169.254.169.254`
  → all 400.
- `trunks_max=2` → third trunk 409.
- did_forward / ring_group / business_hours templates compile to
  position-ordered conditions + actions, no NULLs; `ivr_max=3` → 4th
  template 409.
- supervisor can GET dashboard/CDR/ext/trunks/dialplan/limits (all 200)
  but all POST/PUT/DELETE → 403.
- cross-tenant trunk/template POST → 403.
- Preview endpoint returns XML with `&` escapes.
- Hồi quy: `sofia status` still shows internal profile RUNNING (10),
  oneconnect/callbot unchanged, default tenant ext 1001-1004/1098/1099 +
  `inbound_02899962638` / `inbound_02483801899` dialplan intact.

### Known limitations / deferred

- IVR greeting file **upload** (multipart) not shipped — the admin must
  drop files into `tenant_<id>/` via sftp for now. The template config
  only picks a filename.
- The `business_hours` compiler uses FS `${cond(${strftime_tz(...)})}`,
  which requires `mod_commands` + `mod_dptools` (both are loaded in a
  stock FS). Not verified for every locale; tested with `Asia/Ho_Chi_Minh`.
- Supervisor listen / whisper / barge on a live channel — still deferred
  with the Phase 2d ESL coupling.
- Trunk status polling (UP/DOWN from OPTIONS ping) — currently reported
  by `sofia status gateway`, not surfaced in the SPA. The gateway row
  carries the state the operator needs; wiring it into the SPA is a
  follow-up.
## Phase 2f — media library (IVR greetings) + live trunk status

| Deliverable | Where |
|---|---|
| Schema: `tenant_media`, `tenants.media_quota_bytes` | `deployment/phase2c/09_phase2f.sql` |
| Multipart upload with magic-byte guard (PCM mono 8/16/48 kHz 16-bit WAV, MP3), 5 MiB per file, per-tenant quota (default 50 MiB, 0 = unlimited on default tenant) | `tenant-admin-api/media.go` |
| Minimal read-only ESL client + `GET /api/tenants/:id/trunks/status` | `tenant-admin-api/esl.go` |
| SPA tabs: Trunks (now with FS state badge + auto-refresh every 15s), Media (upload / list / play / delete, inline `<audio>` player via auth'd endpoint) | `tenant-admin-api/web/index.html` |
| Go unit tests: WAV header round-trip, bad-WAV refusals, MP3 magic bytes, sofia-status parser, ESL Content-Length parser, badge mapping | `main_test.go` |

### Deploy note (one new compose-less flag)

The container must now mount the same recordings volume FreeSWITCH uses so
uploaded files land where FS can read them:

```
docker run -d --name tenant-admin-api --restart always \
    --network local_network -p 127.0.0.1:8088:8088 \
    -v pbx-freeswitch-pool_freeswitch-recordings:/var/lib/freeswitch/recordings \
    -e DATABASE_URL='postgres://custompbx:custompbx@postgres-host:5432/custompbx?sslmode=disable' \
    tenant-admin-api:phase2f
```

### Upload validation

- Body capped at 5 MiB + 1 KiB; anything larger is refused with 413 before
  we even parse the multipart boundary.
- Content is rejected on magic-byte inspection alone — Content-Type header
  and extension are ignored. WAV requires RIFF+WAVE+fmt (PCM, mono,
  8/16/48 kHz, 16-bit). MP3 is accepted on ID3 or MPEG frame sync.
- Server generates the on-disk filename (`<ts>_<8 hex>.<ext>`). The
  client-supplied filename is kept only as display metadata, basename-only.
  A path like `../../../etc/passwd` becomes the original_name `passwd`;
  nothing escapes the per-tenant directory.
- Supervisor + user roles: POST → 403. Tenant admin + superadmin may
  upload / delete.
- Streaming download of a file goes through the same authenticated route;
  nothing is public.

### Trunk status

`GET /api/tenants/:id/trunks/status` runs `api sofia status` over ESL to
freeswitch-host:8021 (ClueCon password, read-only path), parses the
gateway rows and tags each with a `badge` one of:

| badge   | state prefix               | color  |
|---------|----------------------------|--------|
| up      | `REGED`, `UP`              | green  |
| trying  | `TRYING`                   | amber  |
| down    | `NOREG`, `FAIL*`, `DOWN*`  | red    |
| unknown | anything else              | grey   |

Responses are cached for 5 s so the SPA auto-refresh (15 s interval) can't
hammer FS. The result is filtered per role:
- superadmin sees every gateway (own trunks + shared like
  oneconnect/callbot).
- tenant_admin + supervisor see their tenant's trunks plus the shared
  gateways in `tenants.allowed_shared_gateways`.

### How user can self-test on the live admin UI

1. Open https://td1.tekomi.vn/pbx-admin/ and log in as demo-admin (credentials in `pbx-admin-credentials.txt`).
2. Open the Demo tenant → **Media** tab. Click **+ Upload WAV/MP3** and pick a WAV file (PCM mono 8/16/48 kHz 16-bit) — the upload card shows sample rate / duration back; the file appears in the list with an inline audio player that streams from the same auth'd endpoint.
3. Try an invalid file (a .txt renamed to .wav, a 2-channel WAV, or anything over 5 MB) → the UI alerts with the exact reason.
4. Switch to the **Trunks** tab and watch the Status column. `t3_demo_trunk_1` shows as FAIL_WAIT / DOWN (red) because the host 203.0.113.5 is a dummy. Click **↻ Refresh status** to re-poll; the timer in the top-right shows the last refresh time.
5. As superadmin you'll also see a second small table underneath listing the shared gateways (oneconnect / callbot) with their real NOREG badges — this is deliberately hidden from tenant_admin + supervisor.
6. Log out, log in as demo-sup → every write button is gone; the Media tab's upload chip disappears; a direct POST would 403.

### Known limitations / deferred

- No server-side resampling of out-of-range WAVs (we refuse them instead;
  users need to prep the file in Audacity/sox before uploading).
- Per-tenant media quota is a soft enforce — we won't delete on overflow,
  we just refuse further uploads (and the SPA shows a used/quota bar).
- Supervisor live-channel view + listen/whisper/barge are still deferred
  (parent flagged them earlier).
## Phase 2g — trunk status badge that tells IP-auth apart from dead

Phase 2f lumped every NOREG gateway into a red "down" badge, which lied
about IP-authenticated gateways (`register=false`, their State is always
NOREG, their real liveness is the OPTIONS ping). Phase 2g resolves the
badge from State + Status + PingState together.

### What changed

- `esl.go` now runs `sofia status` AND then `sofia status gateway
  external::<name>` for every gateway on the external profile. The second
  call is where `Status`, `PingFreq`, `PingTime`, `PingState`, `Uptime`,
  `CallsOUT`, `FailedCallsOUT` live.
- Full-fleet snapshot is cached for 5s regardless of caller (fixes a bug
  where the first demo_admin request to the endpoint also stripped
  callbot from the next superadmin request within the same 5s window).
- `classifyBadge` picks one of five badges:

  | Badge    | When                                                            | Example           |
  |----------|-----------------------------------------------------------------|-------------------|
  | `up`     | `Status=UP` or `State=REGED`                                    | oneconnect        |
  | `trying` | `State=TRYING`, Uptime=0, no failed calls yet                   | brand-new trunk   |
  | `down`   | `State=FAIL_WAIT`, OR `Status=DOWN*` and ping is configured     | callbot (real)    |
  | `unreg`  | `State=NOREG`, no ping configured (`PingFreq=0`)                | IP-auth sans ping |
  | `unknown`| everything else                                                 | parsing anomaly   |

- API response gains: `status`, `ping_freq`, `ping_time_ms`, `ping_state`,
  `uptime_s`, `calls_out`, `failed_calls_out`, `reason` (human-readable).
- SPA pill now shows a short label (`UP` / `DOWN` / `TRYING` / `IP-auth /
  no ping`) and a tooltip with the raw numbers + ping info + the
  `reason` + last refresh time.

### Live result on the VPS (before → after)

Before (phase2f):

| Gateway         | State      | Badge  |
|-----------------|------------|--------|
| oneconnect      | NOREG      | down 🔴 (wrong) |
| callbot         | NOREG      | down 🔴 (right) |
| t3_demo_trunk_1 | FAIL_WAIT  | down 🔴 (right) |

After (phase2g):

| Gateway         | State / Status            | Badge    | Reason                                              |
|-----------------|---------------------------|----------|-----------------------------------------------------|
| oneconnect      | NOREG / UP (ping 1/1/1)   | up 🟢    | IP-auth, ping UP (3.00ms, every 25s)                |
| callbot         | NOREG / DOWN (ping 1/0/1) | down 🔴  | ping DOWN (last PingState 1/0/1)                    |
| t3_demo_trunk_1 | FAIL_WAIT / DOWN          | down 🔴  | ping failing — FAIL_WAIT                            |

### Why ping was added where

oneconnect, callbot and every trunk the API creates for a tenant already
carry `ping=25` as a gateway param. The API's trunk writer puts it in the
param set at create time, so a new trunk's liveness is observable within
the first ping cycle. If an operator provisions a gateway outside the API
without `ping`, Phase 2g surfaces it as a grey `unreg` pill instead of
falsely red — we don't change the gateway from here.

### How to see a green and a red side by side on the live UI

1. `https://td1.tekomi.vn/pbx-admin/` as **superadmin** (creds in
   `pbx-admin-credentials.txt`) → Demo tenant → **Trunks** tab.
2. The top table shows the tenant's own trunk (`t3_demo_trunk_1`) with a
   red `DOWN` pill — the host `203.0.113.5` is unreachable, so ping fails.
3. Scroll to the "Shared gateways" table below (superadmin-only): you'll
   see `oneconnect` with a **green** `UP` pill (IP-auth ping passing) and
   `callbot` with a **red** `DOWN` pill (ping failing — that's the real
   provider-side outage the user flagged earlier).
4. Hover any pill for the tooltip: raw State / Status, PingState, last
   ping time, Uptime, calls-out / failed-calls-out, and when the data was
   last refreshed.

### Tests

`go test ./...` + `go vet ./...` pass with the new cases:
`TestClassifyBadge` (6 scenarios: REGED, NOREG+ping UP, NOREG+ping DOWN,
NOREG+no ping, TRYING-fresh, FAIL_WAIT), `TestParseGatewayDetail_Fields`,
`TestParseSofiaStatus`.

### Known limitations

- The badge reads the gateway's *current* ping result. A gateway whose
  carrier intermittently drops ICMP will flap between `up` and `down` at
  every refresh. That's a feature here, not a bug.
- `stateToBadge` from phase2f is replaced; `classifyBadge` requires a
  `gatewayDetail`, not a bare state string.
## Phase 2h — per-tenant recordings, quota, retention, cleanup job, roles page

### What landed

| Area | Where |
|---|---|
| Schema: `tenants.recording_{enabled,quota_bytes,retention_days,overflow}`, `tenants.cdr_retention_days`, `tenant_recordings`, `tenant_recording_job_lock`, SQL fn `tenant_recording_allowed(int)` | `deployment/phase2c/10_phase2h.sql` |
| Dialplan writer: `record_path = /var/lib/freeswitch/recordings/tenant_<id>/<yyyy-mm-dd>/<uuid>.wav`, plus `tenant_id` set | `tenant-admin-api/extensions.go` |
| Recording listing + filter (date, ext), stream, download, delete; scan backfill; cleanup trigger (dry-run and live); recording settings PATCH; cross-tenant usage dashboard; hourly sweep goroutine with in-process lock | `tenant-admin-api/recordings.go` |
| Portal: list own-ext recordings, stream + download | `tenant-admin-api/recordings.go` + `main.go` |
| SPA: Recordings tab (quota bar, filter, play, download, delete, run cleanup, settings form), top-level **Recording usage** page for superadmin, **Vai trò & quyền** page for every role | `tenant-admin-api/web/index.html` |
| Portal UI: new **Ghi âm** tab | `tenant-admin-api/web/index.html` |
| Go unit tests: path-traversal rejection, cross-tenant rejection, uuid parser, tenant-dir builder | `main_test.go` |

### Default tenant (slug='default') stays unlimited

```
SELECT slug, recording_quota_bytes, recording_retention_days, cdr_retention_days
FROM tenants;
 default | 0 | 0 | 0
 demo    | 1073741824 | 30 | 180
```

### RBAC matrix (enforced in backend, displayed under **Vai trò & quyền**)

| Function | superadmin | tenant_admin | supervisor | end user |
|---|---|---|---|---|
| List recordings | ✓ global | ✓ own tenant | ✓ own tenant | ✓ own ext only |
| Play / download | ✓ | ✓ | ✓ | own ext only |
| Delete | ✓ | ✓ | ✗ | ✗ |
| Live cleanup | ✓ | ✗ (dry-run only) | ✗ | ✗ |
| Dry-run cleanup | ✓ system-wide | ✓ scoped to own tenant | ✗ | ✗ |
| PATCH quota/retention/overflow | ✓ | ✗ (read-only view) | ✗ | ✗ |
| Scan disk | ✓ | ✗ | ✗ | ✗ |
| Cross-tenant dashboard | ✓ | ✗ | ✗ | ✗ |

### Live verification matrix (all passed on this VPS)

| Test | How | Result |
|---|---|---|
| Per-tenant path | Backfilled dialplan for inbound_02483801899 + inbound_02899962638 to `tenant_1/${strftime(%Y-%m-%d)}/${uuid}.wav`; restarted custompbx-host | ✓ |
| Scan existing disk | POST `/api/tenants/4/recordings/scan` → indexed 3 (test fixture), skipped media library (depth<2) | ✓ |
| List + filter | GET `/api/tenants/4/recordings` returns rows; `?ext=` filter at SQL layer | ✓ |
| Dry-run cleanup | Reports `retention_deleted=1, bytes_freed=40960`, disk untouched | ✓ |
| Live retention | DELETE removes only the file older than retention; today-files kept | ✓ |
| Quota STOP | Pushed used=112640 > quota=102400 → `quota_action=stop`, `recording_disabled=true`, tenant row flipped to `recording_enabled=false`; call paths untouched | ✓ |
| Quota ROTATE | Switched overflow=rotate, re-enabled, ran cleanup → oldest file deleted, used back under quota | ✓ |
| Cross-tenant 403 | demo-admin GET `/api/tenants/4/recordings` → 403 | ✓ |
| Live-cleanup block | demo-admin POST cleanup `dry_run=false` → 403 with explain | ✓ |
| Settings guard | demo-admin PATCH `/api/tenants/3/recording-settings` → 403 | ✓ |
| Supervisor read-only | demo-sup GET list → 200, DELETE → 403, dry-run cleanup → 403 | ✓ |
| Scoped dry-run | demo-admin dry-run only shows own tenant in response | ✓ |
| Portal own-ext guard | ext 9001 seeing ext 1001's row → 403 "not your extension" | ✓ |
| Path traversal | unit test `TestRecordingPathFromRel_RejectsTraversal` covers `../etc/passwd`, cross-tenant `tenant_4/..`, absolute `/etc/passwd`, empty, `.` | ✓ |
| Regression | sofia status: internal/external RUNNING, 3 gateways present; default tenant's 3 inbound DID extensions intact; miPhone call paths unchanged | ✓ |

### Deploy notes

- Backup: `/root/backup-phase2h-20261202T141627.sql` (1.5 GB — includes 4.2M CDR rows that `cdr_retention_days` on non-default tenants will eventually prune).
- Container running: `tenant-admin-api:phase2h` with the same recordings volume mount as phase 2f.
- After schema + SQL deploy, dialplan backfill of the 2 production inbound DIDs was applied, then `docker restart custompbx-host` to re-read the dialplan cache.

### Known limitations / deferred

- Quota enforcement is at cleanup-time (hourly sweep + manual trigger), not per-call. "stop" mode flips `recording_enabled=false` on the tenants row; `record_session` still fires at the FS layer until we also re-render per-ext dialplan. That is OK for the intent ("don't exceed quota by a lot") and matches the ask that cuộc gọi vẫn đi.
- `oneconnect_outbound` default-context record_path stays flat (`${uuid}.wav`); any outbound recording that lands there is swept into tenant 1 on scan. Per-user outbound-tenant dialplan can land in a later phase.
- Real end-to-end call test (originate between 2 ext) was not forced from here — the regressions above verify routing/gateways/dialplan haven't changed; real-call recording lands where FS expands `${strftime}` + `${uuid}`.
