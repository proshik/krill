// Run with Node and Playwright. All requests stay on a temporary loopback server.
const assert = require('node:assert/strict');
const fs = require('node:fs');
const http = require('node:http');
const path = require('node:path');
const { chromium } = require('playwright');

const polls = {
  '/apps/3/deployments-list': '<div hx-get="/apps/3/deployments-list" hx-trigger="every 200ms" hx-swap="innerHTML"></div>',
  '/apps/3/status': '<span id="app-state" hx-get="/apps/3/status" hx-trigger="every 200ms" hx-swap="outerHTML"></span>',
  '/statuses': '<div hidden data-canvas-poll hx-get="/statuses" hx-trigger="every 200ms" hx-swap="none"></div>',
};
const scripts = '<script src="/htmx.min.js"></script><script defer src="/app.js"></script>';
const slot = text => `<span id="cp-s-app-3">${text}</span>`;
const server = http.createServer((req, res) => {
  if (req.url === '/htmx.min.js' || req.url === '/app.js') {
    res.setHeader('Content-Type', 'application/javascript');
    return res.end(fs.readFileSync(path.join(__dirname, '../internal/web/static', req.url)));
  }
  res.setHeader('Content-Type', 'text/html');
  if (req.url === '/env') return res.end(`<main id="env">${slot('new')}</main>`);
  const poll = polls[new URL(req.url, 'http://localhost').searchParams.get('poll')];
  res.end(`<!doctype html><head>${scripts}</head><body hx-boost="true"><main>${slot('initial')}</main>
    <aside><a href="/env">close</a>${poll}</aside></body>`);
});

async function run() {
  const browser = await chromium.launch({ executablePath: process.env.CHROMIUM_EXECUTABLE_PATH });
  try {
    await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
    const origin = `http://127.0.0.1:${server.address().port}`;
    const errors = [];
    for (const [url, source] of Object.entries(polls)) {
      const page = await browser.newPage();
      page.setDefaultTimeout(5000);
      page.on('pageerror', err => errors.push(`${url}: ${err.message}`));
      page.on('console', msg => {
        if (msg.type() === 'error') errors.push(`${url}: ${msg.text()}`);
      });
      await page.addInitScript(() => {
        window.started = window.finished = 0;
        document.addEventListener('htmx:beforeRequest', e => {
          if (!e.target.hasAttribute('hx-get')) return;
          window.started++;
          e.detail.xhr.addEventListener('loadend', () => window.finished++);
        });
      });
      let hits = 0;
      await page.route(origin + url, async route => {
        const current = ++hits === 1;
        if (!current) await page.locator('#env').waitFor();
        const badge = url.endsWith('/status') ? source : '';
        // A genuine missing target on the live page must still report an error.
        const missing = current ? '<span id="missing" hx-swap-oob="true"></span>' : '';
        await route.fulfill({ contentType: 'text/html', body: badge + missing +
          `<span id="cp-s-app-3" hx-swap-oob="true">${current ? 'live' : 'stale'}</span>` });
      });
      await page.goto(`${origin}/app?poll=${url}`);
      await page.waitForFunction(() => window.started === 2);
      assert.equal(await page.locator('#cp-s-app-3').textContent(), 'live', url);
      await page.getByRole('link', { name: 'close' }).click();
      await page.waitForFunction(() => window.finished === 2);
      assert.equal(await page.locator('#env #cp-s-app-3').textContent(), 'new', url);
      await page.close();
    }
    assert.deepEqual(errors, Object.keys(polls).map(url => `${url}: htmx:oobErrorNoTarget, #missing`));
  } finally {
    server.close();
    await browser.close();
  }
}

run().catch(err => { console.error(err); process.exitCode = 1; });
