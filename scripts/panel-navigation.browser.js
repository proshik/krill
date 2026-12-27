// Run with Playwright on Projects as an operator and org admin. Needs metrics,
// a project with environments and at least one live node. Read-only.
async (page) => {
  const assert = (ok, message) => { if (!ok) throw new Error(message); };
  const home = new URL(page.url());
  const cluster = page.locator('.nodes-strip');
  const nodes = cluster.getByRole('link');
  assert(await nodes.count() === 1 && await nodes.getAttribute('href') === home.pathname + '/nodes', 'expected one cluster destination');
  assert(await cluster.getByRole('columnheader').count() === 4, 'missing metric headings');
  const rows = cluster.locator('tbody tr');
  assert(await rows.count() && !await rows.locator('a,button').count(), 'expected non-interactive samples');
  assert(await rows.evaluateAll(rs => rs.every(r => r.cells.length === 4 && r.cells[3].querySelector('svg') && r.cells[3].innerText.trim())), 'state needs a symbol and text');
  const projects = await page.locator('.project').evaluateAll(cards => cards.map(card => ({
    links: Array.from(card.querySelectorAll('a'), a => a.pathname),
    environments: card.querySelectorAll('.project-envs li').length,
  })));
  assert(projects.some(p => p.environments), 'expected a project with environments');
  assert(await page.locator('.project-envs a').evaluateAll(links => {
    const accent = getComputedStyle(document.querySelector('.nodes-strip a')).color;
    return links.every(link => {
      const name = getComputedStyle(link.querySelector('.project-env'));
      return name.color === accent && name.textDecorationLine === 'underline' &&
        getComputedStyle(link).textDecorationLine === 'none' && getComputedStyle(link.querySelector('.state')).textDecorationLine === 'none';
    });
  }), 'only the environment name should look like the all-nodes link');
  for (const {links, environments} of projects) {
    assert(links.length === (environments || 1) && new Set(links).size === links.length, 'missing or repeated project entry');
    assert(links.every(href => environments ? /\/environments\/\d+$/.test(href) : /\/projects\/\d+$/.test(href)), 'unexpected project destination');
  }
  await page.setViewportSize({ width: 320, height: 700 });
  assert(await cluster.evaluate(el => el.scrollWidth <= el.clientWidth && document.documentElement.scrollWidth <= innerWidth), 'cluster overflows');
  await nodes.press('Enter');
  await page.waitForURL(home.href + '/nodes');
  await page.goBack();
  await nodes.waitFor();
  await page.goto(home.href + '/topology');
  const lane = page.locator('.lane h2 a').last();
  const href = await lane.getAttribute('href');
  assert(href.startsWith(home.pathname + '/nodes#swarm-'), 'expected a stable node link');
  const destination = page.locator('.lanemap .lane.is-target');
  const checkTarget = async () => {
    await destination.waitFor();
    assert(await destination.evaluate((el, hash) => {
      const box = el.getBoundingClientRect();
      return '#' + el.id === hash && box.top >= document.querySelector('.bar').getBoundingClientRect().bottom - 1 && box.top < innerHeight;
    }, new URL(href, home).hash), 'wrong node or hidden heading');
  };
  await lane.click();
  await checkTarget();
  await page.reload();
  await checkTarget();
  await page.goBack();
  await lane.waitFor();
}
