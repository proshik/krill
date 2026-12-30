package server_test

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/proshik/krill/internal/secret"
)

func TestAutoDeployPanelBrowser(t *testing.T) {
	module := os.Getenv("KRILL_SBK_PLAYWRIGHT")
	if module == "" {
		t.Skip("set KRILL_SBK_PLAYWRIGHT to the installed local Playwright module")
	}
	secret.Init("isolated-auto-deploy-browser-key")
	t.Cleanup(func() { secret.Init("") })
	f := lifecycleServer(t, noopEngine{}, noopBuilder{}, false)
	s := httptest.NewTLSServer(f.Config.Handler)
	defer s.Close()
	value, other := strings.Repeat("7a", 32), strings.Repeat("e9", 32)
	data, err := json.Marshal(map[string]string{
		"module": module, "executable": os.Getenv("KRILL_SBK_CHROMIUM"), "url": s.URL,
		"path": f.ui + "?tab=settings#s-auto", "cookieName": f.cookie.Name, "cookieValue": f.cookie.Value,
		"value": value, "other": other,
	})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "node", "-")
	cmd.Env = []string{"HOME=" + t.TempDir(), "PATH=" + os.Getenv("PATH")}
	cmd.Stdin = strings.NewReader("const fixture = " + string(data) + ";\n" + autoDeployBrowserScript)
	output, err := cmd.CombinedOutput()
	if bytes.Contains(output, []byte(value)) || bytes.Contains(output, []byte(other)) {
		t.Fatal("browser diagnostics reflected a credential")
	}
	if err != nil {
		t.Fatalf("isolated browser flow: %v (%s)", err, strings.TrimSpace(string(output)))
	}
	a, err := f.q.GetApplication(t.Context(), f.id)
	if err != nil || !a.AutoDeploy || !strings.HasPrefix(a.WebhookSecret, "enc:v1:") {
		t.Fatal("browser effects did not persist")
	}
	stored, err := secret.Dec(a.WebhookSecret)
	if err != nil || stored != value {
		t.Fatal("a refused or stale form changed the credential")
	}
}

const autoDeployBrowserScript = `
const {chromium} = require(fixture.module);
const assert = (ok, msg) => { if (!ok) throw new Error(msg); };
(async () => {
  const browser = await chromium.launch({headless:true,executablePath:fixture.executable || undefined,args:['--no-proxy-server','--disable-background-networking']});
  try {
    const ctx = await browser.newContext({locale:'en-US',ignoreHTTPSErrors:true});
    await ctx.route('**/*', route => new URL(route.request().url()).origin === fixture.url ? route.continue() : route.abort());
    await ctx.addCookies([{name:fixture.cookieName,value:fixture.cookieValue,url:fixture.url}]);
    const a = await ctx.newPage(), b = await ctx.newPage(), url = fixture.url + fixture.path;
    a.setDefaultTimeout(7000); b.setDefaultTimeout(7000);
    const res = await a.goto(url);
    await b.goto(url);
    assert(res.headers()['cache-control'] === 'no-store', 'settings cache is not protected');
    assert(await a.locator('#s-auto').getAttribute('hx-history') === 'false', 'settings history is not protected');
    async function enter(page, value, tamper) {
      await page.locator('#auto-secret').fill(value);
      await page.locator('#s-auto input[name=secure_channel_ready]').check();
      if (tamper) await page.locator('#s-auto form[action$="/regenerate"] input[name=kind]').evaluate(el => { el.value = 'github_push'; });
      await page.locator('#s-auto form[action$="/regenerate"] button').click();
      await page.locator('#confirm-ok').click();
    }
    await enter(a, fixture.other, true);
    await a.getByText('could not update auto-deploy',{exact:true}).waitFor();
    await enter(a, fixture.value, false);
    await a.getByText('webhook secret saved. Auto-deploy is still off.',{exact:true}).waitFor();
    assert(await a.locator('#auto-secret').inputValue() === '', 'saved form echoed the credential');
    await enter(b, fixture.other, false);
    await b.getByText('could not update auto-deploy',{exact:true}).waitFor();
    const csrf = await a.request.post(fixture.url + fixture.path.split('?')[0] + '/autodeploy/enable', {
      headers:{Origin:'https://example.com'}, form:{kind:'ci_deploy_hook'}, maxRedirects:0,
    });
    assert(csrf.status() === 403, 'wrong-origin form was not refused');
    await a.locator('#s-auto form[action$="/enable"] button').click();
    await a.locator('#confirm-ok').click();
    await a.locator('#s-auto form[action$="/disable"]').waitFor();
    assert(!(await a.content()).includes(fixture.value), 'enabled page exposed the credential');
  } finally { await browser.close(); }
})().catch(e => { console.error(String(e).split('\n')[0]); process.exitCode = 1; });
`
