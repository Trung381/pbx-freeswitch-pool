# SPA smoke test

The admin SPA at `deployment/phase2c/tenant-admin-api/web/index.html` is a
single-file Alpine 3.14 app. Two bugs in phase 2i/2j/2l broke user-facing
flows on the production host:

1. `saveVPNSettings` / `saveMonitorSettings` called `this.loadTenantDetail()`,
   which did not exist.
2. `tenantForm` / `extForm` / `trunkForm` Slug + Ext + Domain + Name inputs
   used `:disabled="form.id"` instead of `:disabled="!!form.id"`.
   Alpine 3.14.1 treats `undefined` as truthy for `:disabled`, so the fields
   were disabled on "+ New ..." dialogs.
3. The portal "Kết nối VPN" button called `generatePortalVPN()` and
   `qrPortalURL()` which had been planted inside the admin data block.

Phase 2m fixes all three plus a browser-driven static audit script.

## Running the audit

Opening `/pbx-admin/` and `/pbx-admin/portal/` in a browser and running
`window.__smoke_audit__()` (defined in `web/index.html` after this patch)
returns `{missing: []}` for both templates. Any handler referenced in
`@click`, `@submit`, `@change`, `x-init`, or `x-effect` that is not a
function on the active Alpine data stack is listed as "missing".

A Playwright wrapper (`tools/spa_smoke.mjs`) loads the file, mounts both
Alpine templates via `Alpine.initTree`, and asserts both audits are clean.
Run from the repo root:

```bash
cd deployment/phase2c/tenant-admin-api/web/test
npm ci
npx playwright test
```

(The test uses the bundled Chromium; no server needs to be running: the
SPA source is loaded from disk and the API helper is stubbed out to return
`{}` so forms never actually fire.)
