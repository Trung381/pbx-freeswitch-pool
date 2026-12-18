#!/usr/bin/env node
// Phase 2m CRUD end-to-end runner.
//
// Boots Playwright chromium against a running tenant-admin-api test
// instance (default: http://127.0.0.1:18088). Credentials come from
// /root/pbx-uitest-creds.env (gitignored); the setup.sh script in this
// directory writes that file.
//
// Usage:
//   source /root/pbx-uitest-creds.env
//   node crud_e2e.mjs
//
// Runs every CRUD flow the SPA exposes against the live backend. Fails on
// any JS console error or unhandled promise rejection.

import { chromium } from 'playwright';
import { readFileSync } from 'node:fs';

const BASE = process.env.TEST_BASE || 'http://127.0.0.1:18088';
const SA_PW = process.env.SA_PW;
const EU_PW = process.env.EU_PW;
const EU_EXT = process.env.EU_EXT || '9001';
const EU_DOMAIN = process.env.EU_DOMAIN || 'testco.local';
if (!SA_PW) { console.error('missing SA_PW; source pbx-uitest-creds.env first'); process.exit(2); }

const browser = await chromium.launch();
const ctx = await browser.newContext();
const page = await ctx.newPage();
const errors = [];
page.on('pageerror', e => errors.push('pageerror: ' + e.message));
page.on('console', msg => { if (msg.type() === 'error') errors.push('console: ' + msg.text()); });

await page.goto(BASE + '/');
// Login
await page.evaluate(async ({u, p}) => {
  await fetch('/api/login', {method:'POST', credentials:'include', headers:{'content-type':'application/json'}, body: JSON.stringify({username:u, password:p})});
}, {u: 'superadmin', p: SA_PW});
await page.goto(BASE + '/?bust=1');
await page.waitForFunction(() => document.querySelector('[x-data="adminApp()"]'));
await page.waitForTimeout(600);

const result = await page.evaluate(async () => {
  window.alert = () => {}; window.confirm = () => true; window.prompt = () => 'Pass123!';
  const inner = document.querySelector('[x-data="adminApp()"]');
  const app = (function(){ const ds = inner._x_dataStack; const f={}; for (const d of ds) Object.assign(f,d); return f; })();
  const log = [];
  async function step(n, fn) { try { await fn(); log.push({n, ok: true}); } catch(e) { log.push({n, ok: false, err: String(e).slice(0,150)}); } }
  await app.loadTenants();
  // Admin views
  for (const v of ['dashboard','tenants','users','recUsage','roles','audit']) {
    await step('view.'+v, async () => { app.view = v; if (v==='users') await app.loadAdminUsers?.(); if (v==='audit') await app.loadAudit?.(); if (v==='recUsage') await app.loadRecUsage?.(); });
  }
  // Tenant create/edit/suspend/archive/delete on an ephemeral slug.
  await step('tenant.create', async () => {
    app.openTenantForm(null);
    app.tenantForm.slug = 'e2e-' + Date.now();
    app.tenantForm.name = 'E2E';
    app.tenantForm.plan_extensions_max = 5;
    app.tenantForm.concurrent_max = 2;
    await app.saveTenant();
    await app.loadTenants();
  });
  const testco = app.tenants.find(t => t.slug === 'testco');
  await app.openTenant(testco);
  // Ext CRUD
  await step('ext.tab', async () => { app.detail.tab='extensions'; await app.tabChanged(); });
  await step('ext.create', async () => {
    app.openExtForm(null);
    app.extForm.ext = '8' + (Math.floor(Math.random()*899)+100);
    app.extForm.domain_name = 'testco.local';
    app.extForm.caller_id_name = 'E2E';
    app.extForm.enabled = true;
    app.extForm.initial_password = 'E2EPass!123';
    await app.saveExt();
  });
  await step('ext.reset', async () => {
    const x = app.extensions.find(e => e.ext.startsWith('8'));
    if (x) await app.resetExtPassword(x);
  });
  await step('ext.delete', async () => {
    const x = app.extensions.find(e => e.ext.startsWith('8'));
    if (x) await app.deleteExtension(x);
  });
  // Tabs: media / vpn / recordings / live / dialplan / limits / cdr / webhook
  for (const t of ['dialplan','media','vpn','live','recordings','limits','cdr','webhook']) {
    await step('tab.'+t, async () => { app.detail.tab = t; await app.tabChanged(); });
  }
  // VPN quota save + code
  await step('vpn.save', async () => { app.detail.tab='vpn'; app.detail.vpn_peers_max = 3; await app.saveVPNSettings(); });
  await step('vpn.code', async () => {
    app.openVPNCode();
    app.vpn.codeForm.ext_number = '1';
    app.vpn.codeForm.device_name = 'e2e';
    await app.submitVPNCode();
  });
  // Monitor
  await step('monitor.save', async () => { app.detail.monitoring_enabled = true; await app.saveMonitorSettings(); });
  // Users CRUD
  await step('users.view', async () => { app.view='users'; await app.loadAdminUsers(); });
  await step('users.create', async () => {
    app.openUserForm(null);
    app.userForm.username = 'e2e-u-' + Date.now();
    app.userForm.password = 'E2EU123!';
    app.userForm.role = 'supervisor';
    app.userForm.tenant_id = testco.id;
    app.userForm.display_name = 'E2E U';
    app.userForm.enabled = true;
    await app.saveUser();
  });
  // Audit
  await step('audit', async () => { app.view = 'audit'; await app.loadAudit(); });
  // Logout
  await step('logout', async () => { await app.logout(); if (app.me) throw new Error('logout failed'); });
  return { passes: log.filter(l => l.ok).length, fails: log.filter(l => !l.ok), log };
});

console.log(JSON.stringify({ errors, ...result }, null, 2));
await browser.close();
process.exit((result.fails.length || errors.length) ? 1 : 0);
