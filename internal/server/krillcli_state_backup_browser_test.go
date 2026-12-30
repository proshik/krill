package server_test

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"

	"filippo.io/age"
	"github.com/proshik/krill/internal/auth"
	"github.com/proshik/krill/internal/backup"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/org"
	"github.com/proshik/krill/internal/secret"
	"github.com/proshik/krill/internal/server"
	"github.com/proshik/krill/internal/statebackup"
	"github.com/proshik/krill/internal/testutil"
	"github.com/proshik/krill/internal/web/i18n"
)

func TestStateBackupPanelBrowser(t *testing.T) {
	module := os.Getenv("KRILL_SBK_PLAYWRIGHT")
	if module == "" {
		t.Skip("set KRILL_SBK_PLAYWRIGHT to the installed local Playwright module")
	}
	secret.Init("isolated-state-browser-key")
	t.Cleanup(func() { secret.Init("") })
	ctx := t.Context()
	pool := testutil.NewTestDB(t)
	q := db.New(pool)
	orgs := org.NewService(q)
	const email = "state-browser@example.test"
	uid := mkUser(t, q, email)
	o, err := orgs.CreateOrg(ctx, uid, "Browser")
	if err != nil {
		t.Fatal(err)
	}
	if err := q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: uid, IsAdmin: true}); err != nil {
		t.Fatal(err)
	}
	cookie := loginAs(t, q, email)
	recipient, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	mi := testutil.NewMinio(t)
	dst := backup.Destination{Endpoint: mi.Endpoint, Bucket: mi.Bucket(t, "state-browser"), Region: mi.Region, AccessKey: mi.AccessKey, SecretKey: mi.SecretKey}
	if err := backup.CreateBucket(ctx, dst, true); err != nil {
		t.Fatal(err)
	}
	st := statebackup.NewDBStore(q)
	srv := server.New(config.Config{}, auth.NewService(q), orgs, q, nil, nil, nil, nil)
	srv.SetStateBackup(statebackup.New(pool, nil, st, "", true), true)
	h := httptest.NewServer(srv.Router())
	defer h.Close()
	data := map[string]string{"module": module, "executable": os.Getenv("KRILL_SBK_CHROMIUM"), "url": h.URL, "path": "/orgs/" + i64(o.ID) + "/krill-backups",
		"cookieName": cookie.Name, "cookieValue": cookie.Value, "endpoint": dst.Endpoint, "bucket": dst.Bucket,
		"region": dst.Region, "access": dst.AccessKey, "secret": dst.SecretKey, "recipient": recipient.Recipient().String()}
	ru, en := i18n.WithLocale(ctx, "ru"), i18n.WithLocale(ctx, "en")
	for _, key := range []string{"sbk.preview", "sbk.confirm_target", "sbk.confirm_save"} {
		label := i18n.T(ru, key)
		if label == "" || label == i18n.T(en, key) {
			t.Fatalf("expected a distinct Russian translation for %s", key)
		}
		data[key] = label
	}
	fixture, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, "node", "-")
	cmd.Stdin = strings.NewReader("const fixture = " + string(fixture) + ";\n" + stateBackupBrowserScript)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("isolated browser scenario failed: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	saved, err := st.LoadView(ctx)
	if err != nil || saved.Bucket != dst.Bucket || saved.Enabled {
		t.Fatal("browser effects did not persist")
	}
}

const stateBackupBrowserScript = `
const {chromium} = require(fixture.module);
const assert = (ok, name) => { if (!ok) throw new Error(name); };
(async () => {
  const browser = await chromium.launch({headless:true,executablePath:fixture.executable || undefined,args:['--no-proxy-server','--disable-background-networking']});
  try {
    const ctx = await browser.newContext({locale:'en-US'});
    await ctx.addCookies([{name:fixture.cookieName,value:fixture.cookieValue,url:fixture.url}]);
    const a = await ctx.newPage(), b = await ctx.newPage(), url = fixture.url + fixture.path;
    a.setDefaultTimeout(5000); b.setDefaultTimeout(5000);
    await a.goto(url); await b.goto(url);
    async function choose(page) {
      await page.locator('#sbk_endpoint').fill(fixture.endpoint);
      await page.locator('#sbk_bucket').fill(fixture.bucket);
      await page.locator('#sbk_region').fill(fixture.region);
      await page.locator('#sbk_recipient').fill(fixture.recipient);
      await page.getByRole('button',{name:'review settings'}).click();
      await page.getByRole('heading',{name:'review backup target'}).waitFor();
    }
    async function enter(page) {
      await page.locator('#sbk_access_key').fill(fixture.access);
      await page.locator('#sbk_secret_key').fill(fixture.secret);
      await page.getByRole('button',{name:'confirm and save'}).click();
    }
    await choose(a);
    assert(await a.locator('#sbk-confirm-bucket').inputValue() === fixture.bucket, 'wrong normalized preview');
    assert(await a.locator('#sbk-confirm-recipient').inputValue() === fixture.recipient, 'wrong preview recipient');
    assert(await a.locator('#sbk_access_key').inputValue() === '' && await a.locator('#sbk_secret_key').inputValue() === '', 'preview echoed credentials');
    await a.locator('#sbk-confirm-bucket').evaluate(el => { el.value = 'tampered-bucket'; });
    await enter(a);
    await a.getByText('review and confirm the current settings before saving.',{exact:true}).waitFor();
    await a.goto(url);
    await choose(a);
    await enter(a);
    await a.getByText('backup settings saved',{exact:false}).first().waitFor();
    assert(!(await a.content()).includes(fixture.secret), 'saved page echoed secret');
    await b.locator('#sbk_endpoint').fill(fixture.endpoint);
    await b.locator('#sbk_bucket').fill(fixture.bucket);
    await b.locator('#sbk_region').fill(fixture.region);
    await b.locator('#sbk_recipient').fill(fixture.recipient);
    await b.getByRole('button',{name:'review settings'}).click();
    await b.getByText('the settings have changed; reload and review the new values.',{exact:true}).waitFor();
    await a.goto(url);
    const toggle = () => a.locator('form[action$="/enabled"] button');
    await toggle().click();
    await a.locator('#confirm-ok').click();
    await a.waitForFunction(() => document.querySelector('input[name=enabled]')?.value === '0');
    await toggle().click();
    await a.getByText(/next update will not take a snapshot/).waitFor();
    await a.locator('#confirm-ok').click();
    await a.waitForFunction(() => document.querySelector('input[name=enabled]')?.value === '1');
    await ctx.addCookies([{name:'krill_lang',value:'ru',url:fixture.url}]);
    await a.goto(url);
    await a.getByRole('button',{name:fixture['sbk.preview'],exact:true}).click();
    await a.getByRole('heading',{name:fixture['sbk.confirm_target'],exact:true}).waitFor();
    assert(await a.getByRole('button',{name:fixture['sbk.confirm_save'],exact:true}).isVisible(), 'Russian confirm missing');
  } finally { await browser.close(); }
})().catch(e => { console.error(String(e).split('\n')[0]); process.exitCode = 1; });
`
