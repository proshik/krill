package server_test

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"

	db "github.com/proshik/krill/internal/database/gen"
)

func TestDomainPathsPanelBrowser(t *testing.T) {
	module := os.Getenv("KRILL_SBK_PLAYWRIGHT")
	if module == "" {
		t.Skip("set KRILL_SBK_PLAYWRIGHT to the installed Playwright module")
	}
	h, q, orgs := newServer(t)
	const host = "secondary.example.test"
	base, cookie, id := domainFixture(t, h, q, orgs, "primary.example.test")
	d, err := q.CreateDomain(t.Context(), db.CreateDomainParams{ApplicationID: id, Host: host, Paths: "/old"})
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(h)
	defer s.Close()
	data, err := json.Marshal(map[string]string{"module": module, "executable": os.Getenv("KRILL_SBK_CHROMIUM"), "url": s.URL, "page": base + "?tab=domains", "action": base + "/domains/" + i64(d.ID), "cookieName": cookie.Name, "cookieValue": cookie.Value, "host": host, "appID": i64(id)})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "node", "-")
	cmd.Env = []string{"HOME=" + t.TempDir(), "PATH=" + os.Getenv("PATH")}
	cmd.Stdin = strings.NewReader("const fixture = " + string(data) + ";\n" + domainPathsBrowserScript)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("isolated Chromium: %v: %s", err, out)
	}
	if d, err := q.GetDomain(t.Context(), d.ID); err != nil || !d.Exposed || d.Paths != "/api" {
		t.Fatalf("unexpected persisted assignment: %v", err)
	}
}

const domainPathsBrowserScript = `
const {chromium} = require(fixture.module);
const check = (ok, msg) => { if (!ok) throw new Error(msg); };
(async () => {
  const browser = await chromium.launch({headless:true,executablePath:fixture.executable,args:['--no-proxy-server','--disable-background-networking']});
  try {
    const ctx = await browser.newContext({locale:'en-US',viewport:{width:1280,height:800}});
    await ctx.route('**/*', route => new URL(route.request().url()).origin === fixture.url ? route.continue() : route.abort());
    await ctx.addCookies([{name:fixture.cookieName,value:fixture.cookieValue,url:fixture.url}]);
    const a=await ctx.newPage(), b=await ctx.newPage(), url=fixture.url+fixture.page;
    a.setDefaultTimeout(8000); b.setDefaultTimeout(8000);
    const response=await a.goto(url);
    await b.setViewportSize({width:390,height:844});
    await b.goto(url);
    check(response.headers()['cache-control']==='no-store','domain edit page must not be cached');
    check(await a.locator('ul.domains').getAttribute('hx-history')==='false','domain history must be disabled');
    const pathForm=page=>page.locator('form[action="'+fixture.action+'/paths"]').filter({has:page.locator('textarea')});
    async function replace(page,value) {
      const form=pathForm(page);
      await form.locator('[name=paths]').fill(value);
      await form.locator('button').click();
    }
    await replace(a,'/api/');
    await a.getByText('domain settings saved. Check the live route.',{exact:true}).waitFor();
    await a.reload();
    check(await pathForm(a).locator('textarea').inputValue()==='/api','saved path did not survive reload');
    await replace(b,'/stale');
    await b.getByText('domain settings changed. Reload the page and review the settings.',{exact:true}).waitFor();
    check(await pathForm(b).locator('textarea').inputValue()==='/api','stale editor replaced the saved route');
    const csrf=await a.request.post(fixture.url+fixture.action+'/exposure',{headers:{Origin:'https://example.test'},form:{exposed:'true'},maxRedirects:0});
    check(csrf.status()===403,'cross-origin form was accepted');
    const old=await a.request.post(fixture.url+fixture.action+'/exposure',{headers:{Origin:fixture.url},form:{exposed:'on',paths:''},maxRedirects:0});
    check(old.status()===303 && (await old.headersArray()).some(h=>h.name.toLowerCase()==='set-cookie' && h.value.includes('krill_flash=err:')),'old exposure form did not refuse');
    const exposure=a.locator('form[action="'+fixture.action+'/exposure"]');
    const select=exposure.locator('select[name=exposed]');
    check(await select.inputValue()==='false','legacy form changed exposure');
    await select.selectOption('true');
    await Promise.all([a.waitForResponse(r=>r.request().method()==='POST' && r.url().endsWith('/exposure')),exposure.locator('button[type=submit]').click()]);
    await a.reload();
    check(await select.inputValue()==='true','exposure did not persist after reload');
    const off=await a.request.get(fixture.url+'/api/v1/apps/'+fixture.appID+'/domain-paths?host='+fixture.host);
    check(off.status()===404,'Agent API unexpectedly enabled');
    const detach=a.locator('form[action="'+fixture.action+'/delete"]');
    await detach.locator('[name=confirm_host]').fill(fixture.host);
    await detach.locator('button').click();
    await a.locator('dialog#confirm[open]').waitFor();
    await a.keyboard.press('Escape');
    await a.locator('dialog#confirm[open]').waitFor({state:'hidden'});
    check(await detach.count()===1,'cancelled detach removed the assignment');
  } finally { await browser.close(); }
})().catch(e=>{console.error(String(e).split('\n')[0]);process.exitCode=1;});
`
