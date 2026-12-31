package server_test

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestBackupSchedulePanelBrowser(t *testing.T) {
	module := os.Getenv("KRILL_SBK_PLAYWRIGHT")
	if module == "" {
		t.Skip("set KRILL_SBK_PLAYWRIGHT for the isolated browser")
	}
	h, q, orgs := newServer(t)
	org, proj, env, source := seedBackupFixture(t, q, orgs, "schedule-browser@example.test")
	dest := destID(t, q, org)
	cookie := loginAs(t, q, "schedule-browser@example.test")
	live := httptest.NewServer(h)
	defer live.Close()
	home := t.TempDir()
	fixture, err := json.Marshal(map[string]string{
		"module": module, "executable": os.Getenv("KRILL_SBK_CHROMIUM"), "url": live.URL,
		"path": strings.TrimSuffix(backupsBase(org, proj, env, source), "/backups"), "cookieName": cookie.Name, "cookieValue": cookie.Value,
	})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "node", "-")
	cmd.Env = []string{"HOME=" + home, "TMPDIR=" + home, "PATH=" + os.Getenv("PATH")}
	cmd.Stdin = strings.NewReader("const fixture = " + string(fixture) + ";\n" + schedulePanelScript)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("isolated browser failed: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	rows, err := q.ListBackupsByLogicalDB(t.Context(), source)
	if err != nil || len(rows) != 1 || rows[0].DestinationID != dest || rows[0].Schedule != "" || rows[0].Enabled || rows[0].Retention != 7 || rows[0].LastRunAt.Valid {
		t.Fatalf("unexpected schedule after browser scenario: rows=%d err=%v", len(rows), err)
	}
}

const schedulePanelScript = `
const {chromium} = require(fixture.module);
const assert = (ok, label) => { if (!ok) throw new Error(label); };
(async () => {
 const browser = await chromium.launch({headless:true,executablePath:fixture.executable,args:['--no-proxy-server','--disable-background-networking']});
 try {
  const ctx = await browser.newContext({locale:'en-US',viewport:{width:1440,height:900}});
  await ctx.route('**/*', route => {
   const url = route.request().url();
   return url.startsWith(fixture.url+'/') && !url.endsWith('/objects') ? route.continue() : route.abort();
  });
  await ctx.addCookies([{name:fixture.cookieName,value:fixture.cookieValue,url:fixture.url}]);
  const page = await ctx.newPage(), url = fixture.url+fixture.path;
  page.setDefaultTimeout(5000);
  await page.goto(url);
  const csrf = await ctx.request.post(url+'/backups', {headers:{Origin:'https://other.example.test'},form:{stage:'preview',schedule_preset:'off',prefix:'',retention:'7'}});
  assert(csrf.status()===403, 'cross-origin schedule form was not refused');
  const create = page.locator('form.bk-form');
  await create.locator('input[name=schedule_preset][value=off]').check();
  await create.locator('details summary').click();
  await create.locator('input[name=prefix]').fill('invalid//prefix');
  await create.getByRole('button',{name:'review schedule'}).click();
  await page.getByText('invalid backup schedule',{exact:true}).waitFor();
  await create.locator('input[name=schedule_preset][value=off]').check();
  await create.locator('details summary').click();
  await create.locator('input[name=prefix]').fill('browser-copy');
  const seen = page.waitForResponse(res => res.request().method()==='POST' && res.url()===url+'/backups');
  await create.getByRole('button',{name:'review schedule'}).click();
  const preview = await seen;
  assert(await preview.headerValue('cache-control')==='no-store','preview can be cached');
  await page.getByText(/browser-copy\/\.krill-/).waitFor();
  await page.getByRole('button',{name:'confirm schedule'}).click();
  await page.locator('.bk-top').waitFor();
  await page.reload();
  await page.locator('.bk-top').waitFor();
  await page.setViewportSize({width:390,height:844});
  const toggle = page.locator('form[action$="/toggle"]');
  await toggle.locator('input[name=expected_revision]').evaluate(el=>{el.value='0'.repeat(64)});
  await toggle.getByRole('switch').click();
  await page.getByText(/the backup configuration changed/i).waitFor();
  assert((await toggle.getByRole('switch').getAttribute('aria-checked'))==='true','stale form changed enabled state');
  await toggle.getByRole('switch').click();
  await page.getByRole('button',{name:'confirm schedule'}).click();
  await page.reload();
  assert((await toggle.getByRole('switch').getAttribute('aria-checked'))==='false','pause was not persisted');
 } finally { await browser.close(); }
})().catch(e=>{ console.error(String(e).split('\n')[0]); process.exitCode=1; });
`
