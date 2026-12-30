package server_test

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/proshik/krill/internal/secret"
)

func TestNotificationPanelBrowser(t *testing.T) {
	module := os.Getenv("KRILL_SBK_PLAYWRIGHT")
	if module == "" {
		t.Skip("set KRILL_SBK_PLAYWRIGHT to installed local Playwright")
	}
	f := newNotificationFixture(t, false, nil)
	old := f.seed(t, true)
	h := httptest.NewTLSServer(f.h)
	defer h.Close()
	fixture, err := json.Marshal(map[string]string{"module": module, "executable": os.Getenv("KRILL_SBK_CHROMIUM"), "url": h.URL, "path": f.path(""),
		"cookieName": f.cookie.Name, "cookieValue": f.cookie.Value, "token": "420056:browser-replacement", "chat": "-70431192997", "oldToken": testBotToken, "oldChat": testChatID})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "node", "-")
	cmd.Env = append(os.Environ(), "HOME="+t.TempDir())
	cmd.Stdin = strings.NewReader("const fixture = " + string(fixture) + ";\n" + notificationBrowserScript)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("isolated browser scenario failed: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	row := f.row(t)
	token, err := secret.Dec(row.BotToken)
	if err != nil || row.DigestTz != "Europe/Paris" || row.ChatID != "-70431192997" || token != "420056:browser-replacement" || row.NotifyInfra || row.Revision != old.Revision+2 || row.DiskThresholdPct != old.DiskThresholdPct {
		t.Fatal("successful policy and rotation did not persist exactly the expected changes")
	}
}

const notificationBrowserScript = `
const { chromium } = require(fixture.module);
const assert = (ok, name) => { if (!ok) throw new Error(name); };
(async () => {
  const b = await chromium.launch({headless:true, executablePath:fixture.executable || undefined, args:['--disable-background-networking','--no-proxy-server']});
  try {
    const ctx = await b.newContext({ignoreHTTPSErrors:true, locale:'en-US'});
    await ctx.route('**/*', route => route.request().url().startsWith(fixture.url + '/') ? route.continue() : route.abort());
    await ctx.addCookies([{name:fixture.cookieName,value:fixture.cookieValue,url:fixture.url}]);
    const a = await ctx.newPage(), old = await ctx.newPage(), url = fixture.url+fixture.path;
    a.setDefaultTimeout(5000); old.setDefaultTimeout(5000);
    const first = await a.goto(url); await old.goto(url);
    assert(first.headers()['cache-control'] === 'no-store', 'missing no-store');
    assert(await a.locator('[hx-history="false"]').count()>0, 'missing history guard');
    let html = await a.content();
    assert(!html.includes(fixture.oldToken) && !html.includes(fixture.oldChat), 'saved credentials exposed');
    async function policy(page,zone) {
      await page.locator('#notif-digest-tz').fill(zone);
      await page.locator('form[action$="/notifications"]').getByRole('button',{name:'save',exact:true}).click();
    }
    await policy(a,'Europe/Paris');
    await a.getByText('notifications saved',{exact:true}).waitFor();
    assert(await a.locator('#notif-digest-tz').inputValue()==='Europe/Paris','saved policy not visible');
    await policy(old,'America/New_York');
    await old.getByText('settings have changed; reload and review before saving.',{exact:true}).waitFor();
    await a.goto(url);
    await policy(a,'Mars/Olympus');
    await a.getByText('check the notification settings and try again.',{exact:true}).waitFor();
    assert(await a.locator('#notif-digest-tz').inputValue()==='Europe/Paris','invalid policy overwrote saved value');
    await a.goto(url);
    await a.locator('#notif-token').fill(fixture.token);
    await a.locator('#notif-chat-pair').fill(fixture.chat);
    await a.getByRole('button',{name:'review destination change'}).click();
    await a.getByRole('heading',{name:'review notification operation'}).waitFor();
    html=await a.content();
    assert(!html.includes(fixture.token) && !html.includes(fixture.chat),'review echoed protected fields');
    await a.getByRole('button',{name:'confirm this operation'}).click();
    await a.getByRole('heading',{name:'notifications saved'}).waitFor();
  } finally { await b.close(); }
})().catch(e=>{console.error(String(e).split('\n')[0]);process.exitCode=1;});
`
