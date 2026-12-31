package server_test

import (
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"

	db "github.com/proshik/krill/internal/database/gen"
)

func TestMembersPanelBrowser(t *testing.T) {
	module := os.Getenv("KRILL_SBK_PLAYWRIGHT")
	if module == "" {
		t.Skip("set KRILL_SBK_PLAYWRIGHT to the local Playwright module")
	}
	f := newMemberFixture(t, false)
	live := httptest.NewTLSServer(f.h)
	defer live.Close()
	prefix := "/orgs/" + i64(f.org)
	if status := f.post("/account/member-join", f.targetCookie, url.Values{"org_id": {i64(f.org)}, "role": {"member"}, "confirm": {"1"}}, "https://other.example.test").Code; status != 403 {
		t.Fatalf("cross-origin consent: %d", status)
	}
	data, err := json.Marshal(map[string]string{"module": module, "executable": os.Getenv("KRILL_SBK_CHROMIUM"), "url": live.URL, "prefix": prefix, "org": i64(f.org), "cookieName": f.ownerCookie.Name, "owner": f.ownerCookie.Value, "target": f.targetCookie.Value})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "node", "-")
	cmd.Env = append(os.Environ(), "HOME="+t.TempDir())
	cmd.Stdin = strings.NewReader("const f=" + string(data) + ";\n" + membersPanelBrowserScript)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("isolated Chromium: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	m, err := f.q.GetMembership(t.Context(), db.GetMembershipParams{OrganizationID: f.org, UserID: f.target})
	if err != nil || m.Role != "admin" {
		t.Fatal("confirmed membership and role did not persist")
	}
	tokens, err := f.q.ListAPITokensByUserAndOrg(t.Context(), db.ListAPITokensByUserAndOrgParams{OrgID: f.org, UserID: f.owner})
	if err != nil || len(tokens) != 1 || tokens[0].Level != "read" || !tokens[0].ExpiresAt.Valid {
		t.Fatal("protected token did not persist as finite read")
	}
	user, err := f.q.GetUserByEmail(t.Context(), "bootstrap-member@example.test")
	if err != nil || !user.MustChangePassword {
		t.Fatal("legacy bootstrap did not create a password-gated account")
	}
}

const membersPanelBrowserScript = `
const { chromium }=require(f.module);
const assert=(value,label)=>{ if(!value) throw new Error(label); };
(async()=>{
 const browser=await chromium.launch({headless:true,executablePath:f.executable||undefined,args:['--disable-background-networking','--no-proxy-server']});
 try {
  const context=async(cookie,viewport)=>{
   const ctx=await browser.newContext({ignoreHTTPSErrors:true,locale:'en-US',viewport});
   await ctx.route('**/*',r=>r.request().url().startsWith(f.url+'/')?r.continue():r.abort());
   await ctx.addCookies([{name:f.cookieName,value:cookie,url:f.url}]);return ctx;
  };
  const desktop=await context(f.owner,{width:1280,height:900});
  const mobile=await context(f.target,{width:390,height:844});
  const owner=await desktop.newPage(), stale=await desktop.newPage(), target=await mobile.newPage();
  owner.setDefaultTimeout(5000);stale.setDefaultTimeout(5000);target.setDefaultTimeout(5000);
  const path=f.url+f.prefix+'/members';
  const response=await target.goto(f.url+'/account/member-join');
  assert(response.headers()['cache-control']==='no-store','consent response may be cached');
  await target.locator('#join-org').fill(f.org);
  await target.locator('input[name=confirm]').check();
  await target.getByRole('button',{name:'confirm a membership request'}).click();
  const reference=await target.locator('#issued-join-ref').inputValue();
  assert(/^[0-9a-f]{64}$/.test(reference),'missing consent reference');
  await owner.goto(path);
  await owner.locator('#join-ref').fill(reference);
  await owner.locator('form[action$="/members/accept"] input[name=confirm]').check();
  await owner.getByRole('button',{name:'add a confirmed member'}).click();
  await owner.locator('li.member').filter({hasText:'target-members@example.test'}).waitFor();
  await stale.goto(path);
  const row=p=>p.locator('li.member').filter({hasText:'target-members@example.test'});
  const change=async(p,role)=>{
   await row(p).locator('select').selectOption(role);
   await row(p).locator('[data-role-save]').click();
   await p.locator('dialog[open] #confirm-ok').click();
  };
  await change(owner,'admin');
  await owner.getByText('role updated',{exact:true}).waitFor();
  await change(stale,'admin');
  await stale.getByText('membership conflict.',{exact:false}).waitFor();
  await owner.reload();
  assert(await row(owner).locator('select').inputValue()==='admin','role did not persist');
  await owner.locator('#memail').fill('bootstrap-member@example.test');
  await owner.locator('form[action$="/members"]').getByRole('button',{name:'add user',exact:true}).click();
  await owner.locator('#tmp-pass').waitFor();
  await owner.goto(f.url+f.prefix+'/api-tokens');
  await owner.locator('#tname').fill('browser member test');
  await owner.locator('#member-access').selectOption('manage');
  await owner.getByRole('button',{name:'create token',exact:true}).click();
  assert((await owner.locator('#issued-member-token').inputValue()).startsWith('krill_pat_'),'PAT was not displayed on HTTPS');
  await owner.goto(f.url+f.prefix+'/api-tokens');
  assert(await owner.locator('#issued-member-token').count()===0,'PAT was displayed again');
 } finally {await browser.close();}
})().catch(e=>{console.error(String(e).split('\n')[0]);process.exitCode=1;});
`
