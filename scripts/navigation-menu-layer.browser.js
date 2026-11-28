// Run with Playwright's code runner (a function of `page`), starting on an app's
// Settings tab as an org admin. Use an isolated instance with two environments
// in the project and one database server. Start with the default (wide) sheet.
// Only GET navigation is exercised; the confirm dialog is cancelled with Escape.
async (page) => {
  const assert = (condition, message) => { if (!condition) throw new Error(message); };
  const app = page.url();
  const { origin, pathname } = new URL(app);
  const org = pathname.match(/^\/orgs\/\d+/)[0];
  const orgSettings = org + '/settings';
  const orgPicker = page.locator('.envpick--org');
  const envPicker = page.locator('.envpick:not(.envpick--org)');
  const menu = page.locator('.pill--menu');
  const failures = [];
  const check = async (name, run) => {
    try { await run(); } catch (err) { failures.push(name + ': ' + err.message); }
  };
  const open = async (width, url = app) => {
    await page.setViewportSize({ width, height: 900 });
    await page.goto(url);
    await page.locator('.sheet--wide').waitFor({ state: 'visible' });
  };
  const hitAtCenter = async (item) => item.evaluate(el => {
    const r = el.getBoundingClientRect();
    const hit = document.elementFromPoint(r.x + r.width / 2, r.y + r.height / 2);
    return { receivesClick: el.contains(hit), target: hit?.outerHTML.split('>')[0] };
  });
  const follow = async (link, path) => {
    await link.waitFor({ state: 'visible', timeout: 3000 });
    const hit = await hitAtCenter(link);
    assert(hit.receivesClick, path + ' is covered by ' + hit.target);
    await link.click({ timeout: 3000 });
    await page.waitForURL(origin + path, { timeout: 5000 });
  };
  const followOrg = async (path) => {
    await orgPicker.locator('summary').click();
    await follow(orgPicker.locator('.envmenu-group').first().locator(`a[href="${path}"]`), path);
  };
  const followEnv = async () => {
    await envPicker.locator('summary').click();
    const link = envPicker.locator('.envmenu a:not([aria-current]):not(.envmenu-add)').first();
    await follow(link, await link.getAttribute('href', { timeout: 3000 }));
  };
  const followNav = async () => {
    await menu.click();
    await follow(page.locator(`.tabs .tab--org[href="${orgSettings}"]`), orgSettings);
  };

  // Top and bottom links cross different surfaces on a two-row desktop frame.
  for (const path of [org, orgSettings]) {
    await check(`1440px app organization picker → ${path}`, async () => {
      await open(1440);
      await followOrg(path);
    });
  }
  await check('1440px app environment picker', async () => {
    await open(1440);
    await followEnv();
  });
  await check('1440px database server organization picker', async () => {
    await page.goto(origin + org + '/db-servers');
    const server = await page.locator('a.server').first().getAttribute('href', { timeout: 3000 });
    await open(1440, origin + server);
    await followOrg(orgSettings);
  });

  // Just above the in-flow breakpoint and at the last collapsed-nav width.
  for (const width of [961, 1200]) {
    for (const [name, run] of [
      ['organization picker', () => followOrg(orgSettings)],
      ['environment picker', followEnv],
      ['collapsed navigation', followNav],
    ]) {
      await check(`${width}px app ${name}`, async () => {
        await open(width);
        await run();
      });
    }
  }
  for (const [name, run] of [['environment picker', followEnv], ['collapsed navigation', followNav]]) {
    await check(`390px app ${name}`, async () => {
      await open(390);
      await run();
    });
  }

  await check('palette above the open picker, Escape and picker focus', async () => {
    await open(1440);
    const summary = orgPicker.locator('summary');
    await summary.click();
    await page.keyboard.press('Control+k');
    const input = page.locator('#palette input');
    assert(await input.evaluate(el => document.activeElement === el), 'palette did not focus its input');
    assert((await hitAtCenter(input)).receivesClick, 'palette input is covered');
    assert((await hitAtCenter(summary)).target?.includes('id="palette-scrim"'), 'scrim does not cover the header');
    await page.keyboard.press('Escape');
    assert(!(await input.isVisible()) && await orgPicker.getAttribute('open') !== null, 'Escape did not close only the palette');
    await page.keyboard.press('Escape');
    assert(await orgPicker.getAttribute('open') === null, 'Escape did not close the picker');
    assert(await summary.evaluate(el => document.activeElement === el), 'picker did not restore focus to its summary');
    assert(await page.locator('.sheet').isVisible(), 'Escape also closed the sheet');
  });

  await check('native confirm above the header, Escape and focus', async () => {
    await open(1440);
    const remove = page.locator('form#s-del button[type="submit"]');
    const dialog = page.locator('#confirm');
    // Never send a destructive request even if the confirmation breaks.
    await page.route('**/delete', route => route.abort());
    try {
      await remove.click();
      assert(await dialog.evaluate(el => el.matches(':modal') && el.contains(document.activeElement)), 'confirm did not open modally and take focus');
      assert((await hitAtCenter(orgPicker.locator('summary'))).target?.startsWith('<dialog'), 'confirm backdrop does not cover the header');
      await page.keyboard.press('Escape');
      await dialog.waitFor({ state: 'hidden' });
      assert(await remove.evaluate(el => document.activeElement === el), 'confirm did not return focus to its trigger');
    } finally {
      await page.unroute('**/delete');
    }
  });

  if (failures.length) throw new Error(failures.join('\n'));
  return 'PASS: desktop app and database pickers, collapsed navigation with a fixed and an in-flow sheet, palette and confirm layering, Escape and focus';
}
