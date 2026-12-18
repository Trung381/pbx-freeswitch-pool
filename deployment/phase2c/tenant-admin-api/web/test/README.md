# UI CRUD test harness

A sand-boxed tenant-admin-api instance on `127.0.0.1:18088` driven by
Playwright for every SPA CRUD flow. Nothing in this harness writes to the
production `custompbx` database, FreeSWITCH, WireGuard or MinIO — ESL /
MinIO / WG endpoints are deliberately pointed at nowhere so the handlers
that touch them fail cleanly and the SPA renders an error without
crashing.

## Boot

Run on the VPS (one-shot; recreates the test DB + seeds four accounts):

```bash
bash deployment/phase2c/tenant-admin-api/web/test/setup.sh
```

The script:

- drops & recreates database `custompbx_uitest` on `postgres-host`,
  copies a schema-only dump from the real `custompbx`;
- seeds `tenants` (default + `testco`), one `directory_domains` row per
  tenant and a dummy `fs_instances` row (so FK constraints pass);
- starts `tenant-admin-api-test` on `127.0.0.1:18088` with
  `ESL_HOST=127.0.0.1:19999`, `PBX_MINIO_ENDPOINT=127.0.0.1:19998` and
  `WG_CLI=/bin/false` (every real integration unreachable);
- bootstraps a `superadmin` user from `INITIAL_SUPERADMIN_PASSWORD` and
  creates `testco-admin` (tenant_admin), `testco-sup` (supervisor) and
  extension `9001@testco.local` (end user);
- writes all four generated passwords to `/root/pbx-uitest-creds.env`
  (chmod 600; git-ignored path).

## Run the E2E suite

```bash
source /root/pbx-uitest-creds.env
cd deployment/phase2c/tenant-admin-api/web/test
npm ci
node crud_e2e.mjs
```

`crud_e2e.mjs` walks every admin + portal flow (dashboard, tenants CRUD,
extensions, trunks, dialplan templates, media, VPN settings + code,
monitor settings, live calls, recordings, admin users CRUD, audit,
logout) and fails on any JS console error or unhandled rejection.

## Static audit (no backend needed)

```bash
cd deployment/phase2c/tenant-admin-api/web/test
node spa_smoke.mjs
```

Mounts both Alpine templates from the on-disk `index.html` and checks
every `@click` / `@submit` / `@change` / `x-init` / `x-effect` handler
resolves to a function on the live data stack. Zero backend
dependency.

## Teardown

```bash
bash deployment/phase2c/tenant-admin-api/web/test/teardown.sh
```

Drops the test DB, stops the container, removes the creds file and the
`/tmp/pbx-uitest-*` scratch paths. The real `custompbx` DB,
`tenant-admin-api` production container, OpenSIPS, FreeSWITCH, MinIO,
WireGuard are not touched.
