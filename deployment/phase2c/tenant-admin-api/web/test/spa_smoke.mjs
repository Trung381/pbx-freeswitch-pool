#!/usr/bin/env node
// Phase 2m SPA smoke test.
//
// Runs a headless Chromium (via Playwright's bundled chromium) against the
// static web/index.html next to this file. Loads both Alpine templates
// (admin + portal), checks every handler referenced in Alpine attributes
// resolves to a function in the live data stack. Exits non-zero on any
// missing handler.
//
// Zero backend dependency: window.api is stubbed to a no-op so the SPA
// never fires real network calls.
//
// Usage:
//   cd deployment/phase2c/tenant-admin-api/web
//   npm ci
//   node test/spa_smoke.mjs

import { chromium } from 'playwright';
import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { dirname, resolve } from 'node:path';

const here = dirname(fileURLToPath(import.meta.url));
const indexPath = resolve(here, '..', 'index.html');
const html = readFileSync(indexPath, 'utf8');

const browser = await chromium.launch();
const page = await browser.newPage();
await page.setContent(`<!doctype html>
<meta charset="utf-8">
<title>smoke</title>
<script>window.api = async () => ({});</script>
<body></body>`);
await page.addScriptTag({url: 'https://cdn.jsdelivr.net/npm/qrcode-generator@1.4.4/qrcode.min.js'});
await page.addScriptTag({url: 'https://cdn.jsdelivr.net/npm/alpinejs@3.14.1/dist/cdn.min.js'});
await page.waitForFunction(() => !!window.Alpine, null, {timeout: 5000});

const result = await page.evaluate(async (indexHtml) => {
  const wrap = document.createElement('div');
  wrap.innerHTML = indexHtml;
  document.body.appendChild(wrap);
  await new Promise(r => setTimeout(r, 100));
  function audit(templateId, dataExpr) {
    const tmpl = document.getElementById(templateId);
    if (!tmpl) return {error: 'template missing'};
    const mount = document.createElement('div');
    mount.setAttribute('x-data', dataExpr);
    mount.innerHTML = tmpl.innerHTML;
    document.body.appendChild(mount);
    Alpine.initTree(mount);
    const flat = {};
    for (const d of mount._x_dataStack || []) Object.assign(flat, d);
    const re = /(?:@(?:click|submit(?:\.prevent)?|change|input|keydown|keyup|blur|focus)|x-init|x-effect)\s*=\s*"([^"]+)"/g;
    const callRe = /\b([a-zA-Z_][a-zA-Z0-9_]*)\s*\(/g;
    const refs = new Set();
    let m; while ((m = re.exec(tmpl.innerHTML))) {
      let c; while ((c = callRe.exec(m[1]))) refs.add(c[1]);
    }
    const builtins = new Set(['confirm','alert','prompt','console','Object','Array','Number','String','Date','Math','JSON','Boolean','Function','Promise','setTimeout','clearTimeout','setInterval','clearInterval','parseInt','parseFloat','encodeURIComponent','decodeURIComponent','isNaN','isFinite','fetch','event','window','document','parse','toFixed','toLocaleString','slice','replace','trim','toLowerCase','toUpperCase','join','split','map','filter','find','includes','startsWith','endsWith','push','sort','concat','indexOf','getTime','valueOf','length','key','value','catch','if','else','return','typeof','true','false','null','undefined','new','void','this','let','const','var','qrcode','createDataURL','addData','make','assign','watch']);
    const missing = [];
    for (const name of refs) {
      if (builtins.has(name)) continue;
      if (typeof flat[name] === 'function') continue;
      missing.push(name);
    }
    return {totalRefs: refs.size, missing: missing.sort(), keys: Object.keys(flat).length};
  }
  return {admin: audit('tmpl-admin-app', 'adminApp()'), portal: audit('tmpl-portal-app', 'portalApp()')};
}, html);

console.log(JSON.stringify(result, null, 2));
await browser.close();

let fail = false;
for (const [name, r] of Object.entries(result)) {
  if (r.error) { console.error('FAIL', name, r.error); fail = true; }
  else if ((r.missing || []).length) { console.error('FAIL', name, 'missing:', r.missing); fail = true; }
  else { console.log('OK', name, `${r.totalRefs} refs, ${r.keys} data keys`); }
}
process.exit(fail ? 1 : 0);
