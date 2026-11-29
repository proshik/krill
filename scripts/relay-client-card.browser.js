// Run via relay-client-card-fixture.go. All requests stay on its loopback origin.
const assert = require('node:assert/strict');
const { chromium } = require('playwright');

async function run() {
  const url = process.argv[2];
  const origin = new URL(url).origin;
  const browser = await chromium.launch({ executablePath: process.env.CHROMIUM_EXECUTABLE_PATH });
  try {
    const page = await browser.newPage();
    page.setDefaultTimeout(3000);
    const mutations = [];
    await page.route('**/*', async route => {
      const request = route.request();
      if (new URL(request.url()).origin !== origin) return route.abort();
      if (request.method() === 'GET') return route.continue();
      mutations.push(`${request.method()} ${new URL(request.url()).pathname}`);
      return route.fulfill({ status: 204 });
    });
    const failures = [];
    const check = async (name, fn) => {
      try { await fn(); } catch (error) { failures.push(`${name}: ${error.message}`); }
    };
    const open = async (width, view = '') => {
      await page.setViewportSize({ width, height: 900 });
      const res = await page.goto(url + view);
      assert(res?.ok(), 'Link template did not render successfully');
      await page.evaluate(() => document.fonts.ready);
    };
    const clients = page.getByRole('region', { name: 'clients', exact: true });
    const remove = name => clients.getByRole('button', { name: `remove client ${name}`, exact: true });
    const card = name => remove(name).locator('xpath=ancestor::li[1]');
    const rect = locator => locator.evaluate(el => el.getBoundingClientRect().toJSON());
    const centerY = r => r.top + r.height / 2;
    const fitsPage = () => page.evaluate(() => document.documentElement.scrollWidth === innerWidth);
    const wrapped = locator => locator.evaluate(el => {
      const range = document.createRange();
      range.selectNodeContents(el);
      return new Set(Array.from(range.getClientRects(), box => box.top)).size > 1;
    });
    const header = async (name, state, metadata) => {
      const peer = card(name);
      const [title, status, action, details] = await Promise.all([
        rect(peer.getByText(name, { exact: true })), rect(peer.getByText(state, { exact: true })),
        rect(remove(name)), rect(peer.getByText(metadata)),
      ]);
      assert(Math.abs(centerY(title) - centerY(action)) <= 2, 'Remove is not on the name row');
      assert(Math.abs(centerY(status) - centerY(action)) <= 2, 'status is not on the Remove row');
      assert(title.right <= status.left + 1 && status.right <= action.left + 1, 'header items overlap');
      assert(details.top >= action.bottom, 'session metadata is not below the header');
      assert(Math.abs(details.left - title.left) <= 1 && Math.abs(details.right - action.right) <= 1,
        'session metadata does not span the header width');
      return details;
    };
    for (const width of [1440, 1000, 390]) {
      await open(width);
      await check(`${width}px connected client`, async () => {
        const details = await header('edge-one', 'connected', /since .*12 ms.*Krill v1\.2\.3/);
        const services = card('edge-one').getByRole('list');
        const bounds = await rect(services);
        assert(bounds.top >= details.bottom, 'services are not below metadata');
        assert(Math.abs(bounds.left - details.left) <= 1 && Math.abs(bounds.right - details.right) <= 1,
          'services do not span the full metadata width');
        assert(await card('edge-one').getByText(/certificate until .*second session was refused/).isVisible());
        assert(await services.getByText(/↑ 1\.0 KiB ↓ 2\.0 KiB/).isVisible(), 'traffic counters missing');
        assert(await services.getByText(/not on this relay's list/).isVisible(), 'relay off-list state missing');
      });
      await check(`${width}px disconnected client without services`, async () => {
        await header('edge-idle', 'disconnected', /disconnected since .*certificate until/);
        assert.equal(await card('edge-idle').getByRole('list').count(), 0, 'empty services list rendered');
      });
      await check(`${width}px long path and destination`, async () => {
        const peer = card('edge-long');
        const path = peer.getByText(/^demo\/staging\/longworker/);
        const destination = peer.getByText(/^longdestination.*\.example\.test:443$/);
        const row = await rect(peer.getByRole('listitem'));
        const [p, d] = await Promise.all([rect(path), rect(destination)]);
        assert(await fitsPage(), 'long content causes horizontal page scrolling');
        assert([p, d].every(box => box.left >= row.left && box.right <= row.right),
          'long content extends outside its row');
        assert(p.right <= d.left + 1 || p.bottom <= d.top + 1, 'path and destination overlap');
        assert(await wrapped(path) && await wrapped(destination), 'long path or destination does not wrap');
        assert(await peer.getByText(/refused: it speaks link protocol 99/).isVisible());
      });
    }
    await check('390px Remove dialog, cancellation and original POST', async () => {
      const button = remove('edge-one');
      const dialog = page.getByRole('dialog', { name: 'remove client edge-one?' });
      const show = async () => {
        await button.click();
        assert(await dialog.evaluate(el => el.matches(':modal') && el.contains(document.activeElement)),
          'Remove did not open the modal and take focus');
        assert(await dialog.getByText(/its session ends now and its certificate stops working/).isVisible());
        assert.equal(mutations.length, 0, 'Remove submitted before confirmation');
      };
      for (const cancel of [() => dialog.getByRole('button', { name: 'cancel' }).click(), () => page.keyboard.press('Escape')]) {
        await show();
        await cancel();
        await dialog.waitFor({ state: 'hidden' });
        assert(await button.evaluate(el => document.activeElement === el), 'cancel did not restore focus');
        assert.equal(mutations.length, 0, 'cancel submitted a request');
      }
      await show();
      const request = page.waitForRequest(req => req.method() !== 'GET', { timeout: 3000 });
      await dialog.getByRole('button', { name: 'remove', exact: true }).click();
      const sent = await request;
      assert.equal(sent.method(), 'POST');
      assert.equal(sent.url(), `${url}/peers/1/remove`);
      assert(await button.isVisible(), 'fixture client disappeared');
    });
    await check('390px empty relay list', async () => {
      await open(390, '?view=empty');
      assert(await clients.getByText(/no clients yet/).isVisible());
      assert.equal(await clients.getByRole('list').count(), 0);
      assert(await fitsPage());
    });
    await check('1440px client service list', async () => {
      await open(1440, '?view=client');
      const services = page.getByRole('region', { name: 'services', exact: true });
      const path = await rect(services.getByText('demo/staging/worker', { exact: true }));
      const destination = await rect(services.getByText('api.example.test:443', { exact: true }));
      assert(path.right <= destination.left + 1 && path.top <= destination.bottom && path.bottom >= destination.top,
        'client service path and destinations are no longer side by side');
      assert(await services.getByText(/the relay no longer allows it/).isVisible());
    });
    if (failures.length) throw new Error(failures.join('\n'));
    console.log('PASS: relay card geometry at 1440/1000/390px, long and empty content, Remove dialog and POST, client services');
  } finally {
    await browser.close();
  }
}

run().catch(error => {
  console.error(error.message);
  process.exitCode = 1;
});
