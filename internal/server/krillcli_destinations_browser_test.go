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

func TestBackupDestinationPanelBrowser(t *testing.T) {
	module := os.Getenv("KRILL_SBK_PLAYWRIGHT")
	if module == "" {
		t.Skip("set KRILL_SBK_PLAYWRIGHT for the isolated browser")
	}
	destinationEncryption(t)
	e, orgID, _ := destinationServer(t, true, true)
	cookie := loginAs(t, e.q, "destination-owner@example.com")
	sink, requests := destinationSink(t)
	live := httptest.NewServer(e.h)
	defer live.Close()
	home := t.TempDir()
	fixture, err := json.Marshal(map[string]string{
		"module": module, "executable": os.Getenv("KRILL_SBK_CHROMIUM"), "url": live.URL,
		"path": "/orgs/" + i64(orgID) + "/destinations", "cookieName": cookie.Name, "cookieValue": cookie.Value,
		"endpoint": sink.URL, "access": destinationAccessMarker, "secret": destinationSecretMarker,
	})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "node", "-")
	cmd.Env = []string{"HOME=" + home, "TMPDIR=" + home, "PATH=" + os.Getenv("PATH")}
	cmd.Stdin = strings.NewReader("const fixture = " + string(fixture) + ";\n" + destinationPanelScript)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("browser scenario failed: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	rows, err := e.q.ListDestinationsByOrg(t.Context(), orgID)
	if err != nil || len(rows) != 1 || rows[0].Name != "browser-storage" || requests.Load() != 2 {
		t.Fatalf("browser effects: rows=%d HEAD=%d err=%v", len(rows), requests.Load(), err)
	}
	value, err := secret.Dec(rows[0].SecretKey)
	if err != nil || value != destinationSecretMarker || value == rows[0].SecretKey {
		t.Fatal("browser did not save an encrypted pair")
	}
}

const destinationPanelScript = `
const {chromium} = require(fixture.module);
const assert = (ok, name) => { if (!ok) throw new Error(name); };
(async () => {
 const browser = await chromium.launch({headless:true,executablePath:fixture.executable || undefined,args:['--no-proxy-server','--disable-background-networking']});
 try {
  const ctx = await browser.newContext({locale:'en-US'});
  await ctx.addCookies([{name:fixture.cookieName,value:fixture.cookieValue,url:fixture.url}]);
  const page = await ctx.newPage(), url = fixture.url + fixture.path;
  page.setDefaultTimeout(5000);
  const resp = await page.goto(url);
  assert((await resp.headerValue('cache-control')) === 'no-store','storage page can be cached');
  assert((await page.locator('#dst-ak').getAttribute('type')) === 'password','access key is not masked');
  assert(await page.locator('form[hx-history=false]').count() === 1,'storage form may enter HTMX history');
  async function fill(name,bucket) {
   await page.locator('#dst-name').fill(name);
   await page.locator('#dst-bucket').fill(bucket);
   await page.locator('#dst-ep').fill(fixture.endpoint);
   await page.locator('#dst-ak').fill(fixture.access);
   await page.locator('#dst-sk').fill(fixture.secret);
   await page.locator('form[hx-history=false] button[type=submit]').click();
  }
  await fill('denied-storage','denied-bucket');
  await page.getByText('cannot access bucket with these credentials',{exact:true}).waitFor();
  assert(!(await page.content()).includes(fixture.secret),'failed form echoed secret');
  await fill('browser-storage','fixture-bucket');
  await page.getByText('destination created',{exact:true}).waitFor();
  assert(!(await page.content()).includes(fixture.access) && !(await page.content()).includes(fixture.secret),'successful form echoed credentials');
  await page.locator('input[name=expected_revision]').evaluate(el => { el.value = '0'.repeat(64); });
  await page.locator('form[action$="/delete"] button[type=submit]').click();
  await page.locator('#confirm-ok').click();
  await page.getByText('settings not saved. Reload the page and review the latest settings before saving again.',{exact:true}).waitFor();
  await page.getByText('browser-storage',{exact:true}).waitFor();
 } finally { await browser.close(); }
})().catch(e => { console.error(String(e).split('\n')[0]); process.exitCode = 1; });
`
