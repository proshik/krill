// Playwright, starting on Projects as an operator and organization admin.
// Hold a real boosted Nodes response across a later choice, then release it.
async (page) => {
  const home = page.url();
  const stale = [];
  await page.setViewportSize({ width: 1440, height: 900 });
  const hold = async url => {
    let release;
    const gate = new Promise(resolve => { release = resolve; });
    await page.route(url, async route => {
      const response = await route.fetch();
      await gate;
      await route.fulfill({ response });
    }, { times: 1 });
    return release;
  };
  for (const action of ['link', 'Back', 'double click']) {
    await page.goto(home);
    await page.locator('.tabs a[href$="/topology"]').click();
    await page.waitForURL(home + '/topology');
    await page.locator('.topomap').waitFor();
    const link = page.locator('.tabs a[href$="/nodes"]');
    const settings = page.locator('.tabs a[href$="/settings"]');
    await link.evaluate(el => {
      window.nodesSent = window.nodesDone = 0;
      el.addEventListener('htmx:beforeSend', e => {
        window.nodesSent++;
        e.detail.xhr.addEventListener('loadend', () => window.nodesDone++);
      });
    });
    const releaseNodes = await hold(home + '/nodes');
    const double = action === 'double click';
    const releaseSettings = double && await hold(home + '/settings');
    if (double) await settings.evaluate(el => el.addEventListener('htmx:beforeSend', e => {
      e.detail.xhr.addEventListener('loadend', () => { window.settingsDone = true; });
    }, { once: true }));
    const dest = action === 'Back' ? home : home + '/settings';
    const expected = page.locator(action === 'Back' ? '.projects' : '.subnav');
    try {
      if (double) await link.dblclick();
      else await link.click();
      await page.locator('.nav-progress').waitFor();
      if (action === 'Back') await page.goBack();
      else await settings.click();
      if (double) {
        await page.locator('.tabs a[href$="/settings"][aria-busy=true]').waitFor();
        releaseNodes();
        await page.waitForFunction(() => window.nodesDone > 0 && window.nodesDone === window.nodesSent);
      } else {
        await page.waitForURL(dest);
        await expected.waitFor();
      }
    } finally {
      releaseNodes();
      if (double) releaseSettings();
    }
    await page.waitForFunction(waitSettings => window.nodesDone > 0 && (!waitSettings || window.settingsDone), double);
    await page.locator('.nav-progress').waitFor({ state: 'hidden' });
    await page.evaluate(() => new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve))));
    const leftover = await page.locator('.lanemap, .nav-progress:visible, [aria-busy=true]').evaluateAll(es => es.map(e => e.className));
    const sent = await page.evaluate(() => window.nodesSent);
    if (sent !== 1 || page.url() !== dest || !await expected.isVisible() || leftover.length) {
      stale.push(`${action}: ${sent} Nodes GETs, ${new URL(page.url()).pathname} (${leftover.join(', ')})`);
      continue;
    }
    if (action === 'Back') await page.goForward();
    else await page.goBack();
    await page.waitForURL(home + '/topology');
    await page.locator('.topomap').waitFor();
  }
  if (stale.length) throw new Error('late Nodes response after ' + stale.join(', '));
}
