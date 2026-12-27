package server_test

import (
	"compress/gzip"
	"errors"
	"io"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"

	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/server"
	"github.com/proshik/krill/internal/web"
)

func (f sheetFixture) requestPanel(path string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", path, nil)
	req.AddCookie(f.cookie)
	req.Header.Set("HX-Request", "true")
	req.Header.Set(server.AssetHeader, web.AssetVersion)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	return rec
}

func TestPanelCompressionOptIn(t *testing.T) {
	f := newSheetFixture(t, noopEngine{}, "image")
	for i := range 5 {
		f.deploy(t, "web:v"+strconv.Itoa(i))
	}
	env, _, _ := strings.Cut(f.base, "/apps/")
	gzipHeaders := map[string]string{"Accept-Encoding": "br, gzip"}
	for _, path := range []string{env, f.base, f.base + "/deployments-list"} {
		raw := f.requestPanel(path, map[string]string{"Accept-Encoding": "gzip;q=0"})
		rec := f.requestPanel(path, gzipHeaders)
		if raw.Code != 200 || raw.Header().Get("Content-Encoding") != "" || raw.Header().Get("Vary") != "Accept-Encoding" || rec.Header().Get("Content-Encoding") != "gzip" || rec.Header().Get("Content-Length") != strconv.Itoa(rec.Body.Len()) {
			t.Errorf("%s: raw %v; encoded %v", path, raw.Header(), rec.Header())
			continue
		}
		zr, err := gzip.NewReader(rec.Body)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(zr)
		zr.Close()
		if err != nil || string(data) != raw.Body.String() {
			t.Errorf("%s changed under gzip: %v", path, err)
		}
	}
	for _, tab := range []string{"variables", "settings", "metrics", "terminal", "logs"} {
		if rec := f.requestPanel(f.base+"?tab="+tab, gzipHeaders); rec.Code != 200 || rec.Header().Get("Content-Encoding") != "" {
			t.Errorf("tab %s: %d %v", tab, rec.Code, rec.Header())
		}
	}
	gzipHeaders["Upgrade"] = "websocket"
	if rec := f.requestPanel(f.base, gzipHeaders); rec.Header().Get("Content-Encoding") != "" {
		t.Error("upgrade must bypass compression")
	}
}

func TestPanelDomainsCompressionWithBasicAuth(t *testing.T) {
	h, q, svc := newServer(t)
	base, cookie, _, domainID, _ := rpFixture(t, h, q, svc, "operator@example.org")
	const password = "synthetic-panel-password"
	added := postForm(t, h, base+"/domains/"+i64(domainID)+"/basic-auth", cookie, url.Values{
		"username": {"sample-viewer"}, "password": {password},
	})
	domain, err := q.GetDomain(t.Context(), domainID)
	if err != nil {
		t.Fatal(err)
	}
	hash, ok := basicAuthHash(domain.BasicAuthUsers, "sample-viewer")
	if !ok || hash == "" {
		t.Fatal("missing stored Basic Auth entry")
	}
	f := sheetFixture{h: h, cookie: cookie}
	path := base + "?tab=domains"
	headers := map[string]string{"HX-Boosted": "true", "Accept-Encoding": "gzip"}
	rec := f.requestPanel(path, headers)
	if rec.Code != 200 || rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("domains: HTTP %d, encoding %q", rec.Code, rec.Header().Get("Content-Encoding"))
	}
	zr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	data, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	body := string(data)
	if !strings.Contains(body, "<code>sample-viewer</code>") || strings.Contains(body, password) || strings.Contains(body, hash) {
		t.Error("domains must display only the Basic Auth username")
	}
	headers["Cookie"] = cookie.String() + "; krill_flash=" + flashCookieValue(added)
	if flash := f.requestPanel(path, headers); flash.Code != 200 || flash.Header().Get("Content-Encoding") != "" || !strings.Contains(flash.Body.String(), "data-toast-auto") {
		t.Error("the flash after adding a Basic Auth user must render without compression")
	}
}

func TestPanelInlineCredentialsBypassCompressionAndLiveVersion(t *testing.T) {
	f := newSheetFixture(t, noopEngine{}, "dockerfile")
	if err := f.q.UpdateApplicationSource(t.Context(), db.UpdateApplicationSourceParams{
		ID: f.app.ID, GitUrl: "https://user:fixture@git.example.org/shop.git", GitBranch: "main", DockerfilePath: "Dockerfile",
	}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{f.base, f.base + "/deployments-list", f.base + "?tab=domains"} {
		rec := f.requestPanel(path, map[string]string{"Accept-Encoding": "gzip"})
		if rec.Code != 200 || rec.Header().Get("Content-Encoding") != "" || rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: private configured source must stay uncompressed and uncached", path)
		}
		if !strings.HasSuffix(path, "?tab=domains") && !strings.Contains(rec.Body.String(), `id="deploy-live" data-version=""`) {
			t.Errorf("%s: private configured source must stay unversioned", path)
		}
	}
}

func panelVersion(t *testing.T, body, id string) string {
	t.Helper()
	m := regexp.MustCompile(`id="` + id + `"[^>]*data-version="([^"]*)"`).FindStringSubmatch(body)
	if len(m) != 2 {
		t.Fatalf("no DOM version for %s", id)
	}
	return m[1]
}

func TestCanvasFirstPollClearsDotFromNewerSheetRead(t *testing.T) {
	// The bulk read sees a stopped app, but the sheet sees it running with
	// unapplied settings. The next bulk read still reports it stopped.
	eng := runsEngine{snap: &runsSnapshot{
		bulk:  &docker.ServiceState{Found: true},
		state: docker.ServiceState{Found: true, Desired: 1, Running: 1},
		tasks: []docker.TaskPlacement{{NodeID: "n1", State: "running", Desired: "running"}},
	}}
	h, q, svc, _, dep := buildDeployServer(t, nil, eng)
	base, cookie, id := domainFixture(t, h, q, svc, "split.example.org")
	waitDeployment(t, q, dep.Enqueue(id, "manual"), "done")
	if err := q.UpdateApplicationEnvClassified(t.Context(), db.UpdateApplicationEnvClassifiedParams{ID: id, EnvText: "MODE=new", EnvPublicKeys: []string{}}); err != nil {
		t.Fatal(err)
	}
	f := sheetFixture{h: h, cookie: cookie}
	page := f.get(t, base)
	if !canvasDot(page, id) || !pendingMarker.MatchString(page) {
		t.Fatal("the sheet and card must initially show the pending change")
	}
	if rec := f.requestPanel(base+"/deployments-list", map[string]string{
		"X-Krill-History": panelVersion(t, page, "deployments-list"),
		"X-Krill-Summary": panelVersion(t, page, "deploy-summary"),
		"X-Krill-Live":    panelVersion(t, page, "deploy-live"),
	}); rec.Code != 204 {
		t.Errorf("unchanged sheet returned %d, want 204", rec.Code)
	}
	env, _, _ := strings.Cut(base, "/apps/")
	poll := func(version string) *httptest.ResponseRecorder {
		return f.requestPanel(env+"/statuses", map[string]string{"X-Krill-Canvas": version})
	}
	first := poll(panelVersion(t, page, "canvas-live"))
	if first.Code != 200 || !strings.Contains(first.Body.String(), `id="cp-s-app-`+i64(id)+`" hx-swap-oob="true"></span>`) {
		t.Fatalf("first canvas poll must clear the visible dot, got HTTP %d", first.Code)
	}
	if next := poll(panelVersion(t, first.Body.String(), "canvas-live")); next.Code != 204 {
		t.Errorf("unchanged canvas after clearing the dot returned %d, want 204", next.Code)
	}
}

func TestPanelPollUsesDisplayedFragments(t *testing.T) {
	snap := &runsSnapshot{state: docker.ServiceState{Found: true, Desired: 1, Running: 1}, tasks: []docker.TaskPlacement{{NodeID: "n1", State: "running", Desired: "running"}}}
	f := newSheetFixture(t, runsEngine{snap: snap}, "image")
	f.deploy(t, "web:old")
	f.deploy(t, "web:new")
	env, _, _ := strings.Cut(f.base, "/apps/")
	page := f.get(t, f.base)
	path := f.base + "/deployments-list"
	hints := map[string]string{
		"X-Krill-History": panelVersion(t, page, "deployments-list"),
		"X-Krill-Summary": panelVersion(t, page, "deploy-summary"),
		"X-Krill-Live":    panelVersion(t, page, "deploy-live"),
	}
	unchanged := func(path string, headers map[string]string) {
		t.Helper()
		rec := f.requestPanel(path, headers)
		if rec.Code != 204 || rec.Body.Len() != 0 || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: wanted empty 204, got %d %s", path, rec.Code, plainText(rec.Body.String()))
		}
	}
	unchanged(path, hints)
	canvas := map[string]string{"X-Krill-Canvas": panelVersion(t, page, "canvas-live")}
	unchanged(env+"/statuses", canvas)
	if rec := f.requestPanel(path, nil); rec.Code != 200 || !strings.Contains(rec.Body.String(), "web:old") {
		t.Fatal("no hints must give a full response")
	}
	viewer := f
	uid := mkUser(t, f.q, "viewer@example.org")
	viewer.cookie = loginAs(t, f.q, "viewer@example.org")
	if rec := viewer.requestPanel(path, hints); rec.Code != 404 {
		t.Errorf("hint bypassed membership check: %d", rec.Code)
	}
	if _, err := f.q.CreateMember(t.Context(), db.CreateMemberParams{OrganizationID: f.orgID, UserID: uid, Role: "member"}); err != nil {
		t.Fatal(err)
	}
	if rec := viewer.requestPanel(path, hints); rec.Code != 200 || !oobRE("deploy-summary").MatchString(rec.Body.String()) || strings.Contains(rec.Body.String(), `form="stop-form"`) {
		t.Error("an owner's hints kept privileged buttons for a viewer")
	}
	delta := func() string {
		t.Helper()
		rec := f.requestPanel(path, hints)
		body := rec.Body.String()
		if rec.Code != 200 || rec.Header().Get("HX-Reswap") != "none" || strings.Contains(body, "web:old") {
			t.Fatalf("live change replaces history: %d %s", rec.Code, plainText(body))
		}
		return body
	}
	snap.tasks[0].NodeID = "n2"
	snap.tasks[0].NodeName = "worker-2"
	var body string
	for range 2 { // Simulate a response lost before the DOM swap.
		body = delta()
		if !strings.Contains(body, "worker-2") || !oobRE("app-runs").MatchString(body) {
			t.Error("missing changed placement")
		}
	}
	hints["X-Krill-Live"] = panelVersion(t, body, "deploy-live")
	unchanged(path, hints)
	snap.tasksErr = errors.New("unavailable")
	if err := f.q.UpdateApplicationImage(t.Context(), db.UpdateApplicationImageParams{ID: f.app.ID, Image: "web", Tag: "next"}); err != nil {
		t.Fatal(err)
	}
	body = delta()
	if !strings.Contains(body, "web:next") || strings.Contains(body, `id="app-runs"`) {
		t.Error("failed read must keep placement and update configured source")
	}
	hints["X-Krill-Live"] = panelVersion(t, body, "deploy-live")
	snap.tasksErr = nil
	if !strings.Contains(delta(), "worker-2") {
		t.Fatal("recovery did not refresh live pair")
	}
	snap.state = docker.ServiceState{Found: true}
	snap.tasks = nil
	if body := delta(); !oobRE("deploy-summary").MatchString(body) || !strings.Contains(body, ">start<") {
		t.Error("stopping must refresh controls independently of history")
	}
	if rec := f.requestPanel(env+"/statuses", canvas); rec.Code != 200 || !oobRE("canvas-live").MatchString(rec.Body.String()) {
		t.Error("canvas did not refresh on stop")
	}
	hints["Accept-Language"] = "ru"
	if rec := f.requestPanel(path, hints); rec.Code != 200 || !strings.Contains(rec.Body.String(), "web:old") {
		t.Error("stale locale kept previous history")
	}
	delete(hints, "Accept-Language")
	f.deploy(t, "web:next")
	if rec := f.requestPanel(path, hints); rec.Code != 200 || rec.Header().Get("HX-Reswap") != "" || !strings.Contains(rec.Body.String(), "web:new") {
		t.Error("a new success must move the last success into history")
	}
}
