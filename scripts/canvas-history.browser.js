// Playwright on an environment with a tall canvas. The last system must
// have a unique searchable name and start below the viewport at minimum zoom.
async (page) => {
  await page.setViewportSize({ width: 1440, height: 740 });
  const home = page.url();
  const groups = page.locator('.grp[id^="system-"]');
  const last = groups.last();
  const hash = '#' + await last.getAttribute('id');
  const position = () => groups.evaluateAll(gs => {
    const y = g => g.querySelector('h2').getBoundingClientRect().top;
    return { first: y(gs[0]), last: y(gs.at(-1)), height: innerHeight, bar: document.querySelector('.orgrow').getBoundingClientRect().bottom };
  });
  await page.evaluate(() => document.fonts.ready);
  const start = await position();
  if (start.last < start.height || start.first < start.bar) throw new Error('expected a tall canvas at its default position');
  const name = await last.locator('h2').innerText();
  await page.locator('[data-palette-open]').click();
  await page.locator('#palette input').fill(name);
  await page.locator(`#palette-results a[href$="${hash}"]`).click();
  const checkDestination = async () => {
    await page.waitForURL(home + hash);
    await page.locator(hash + '.is-target').waitFor();
    const p = await position();
    if (p.last < p.bar || p.last >= p.height) throw new Error(`target not visible at ${p.last}`);
  };
  await checkDestination();
  await page.goBack();
  await page.waitForURL(home);
  await page.locator('.grp.is-target').waitFor({ state: 'detached' });
  const back = await position();
  await page.goForward();
  await checkDestination();
  if (Math.abs(back.first - start.first) > 1) throw new Error(`Back placed first system at ${back.first} instead of ${start.first}`);
}
