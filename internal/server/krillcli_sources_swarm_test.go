package server_test

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http/cgi"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/swarm"
	dockerclient "github.com/docker/docker/client"
	"github.com/moby/moby/api/types/container"
	moby "github.com/moby/moby/api/types/network"
	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/builder"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/docker"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

func TestSourcesIsolatedSwarm(t *testing.T) {
	if os.Getenv("KRILL_SOURCES_FIXTURE") != "isolated-dind" {
		t.Skip("requires an explicit disposable DinD run")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	host := os.Getenv("DOCKER_HOST")
	if !strings.HasPrefix(host, "unix://") || !strings.HasSuffix(host, "/.colima/default/docker.sock") {
		t.Fatal("expected the Colima socket for fixture creation only")
	}
	outer, err := dockerclient.NewClientWithOpts(dockerclient.WithHost(host), dockerclient.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	defer outer.Close()
	for _, image := range []string{"docker:28-dind", "registry:2.8.3"} {
		if _, _, err := outer.ImageInspectWithRaw(ctx, image); err != nil {
			t.Fatalf("fixture requires cached %s: %v", image, err)
		}
	}
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{Started: true, ContainerRequest: testcontainers.ContainerRequest{
		Image: "docker:28-dind", ExposedPorts: []string{"2376/tcp"},
		HostConfigModifier: func(h *container.HostConfig) {
			h.Privileged = true
			h.PortBindings = moby.PortMap{moby.MustParsePort("2376/tcp"): {{HostIP: netip.MustParseAddr("127.0.0.1"), HostPort: "0"}}}
		},
		WaitingFor: wait.ForLog("API listen on").WithOccurrence(2),
	}})
	testcontainers.CleanupContainer(t, c)
	if err != nil {
		t.Fatal(err)
	}
	port, err := c.MappedPort(ctx, "2376/tcp")
	if err != nil {
		t.Fatal(err)
	}
	endpoint := "tcp://127.0.0.1:" + port.Port()
	addr, err := c.ContainerIP(ctx)
	if err != nil {
		t.Fatal(err)
	}
	certs := t.TempDir()
	for _, name := range []string{"ca.pem", "cert.pem", "key.pem"} {
		r, err := c.CopyFileFromContainer(ctx, "/certs/client/"+name)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(r)
		r.Close()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(certs, name), b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	mgr, err := dockerclient.NewClientWithOpts(dockerclient.WithHost(endpoint), dockerclient.WithTLSClientConfig(
		filepath.Join(certs, "ca.pem"), filepath.Join(certs, "cert.pem"), filepath.Join(certs, "key.pem")), dockerclient.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mgr.Close() })
	if _, err := mgr.SwarmInit(ctx, swarm.InitRequest{ListenAddr: "0.0.0.0:2377", AdvertiseAddr: addr}); err != nil {
		t.Fatal(err)
	}
	eng := docker.EngineForClient(mgr)
	if made, err := eng.NetworkEnsure(ctx, "test"); err != nil || !made {
		t.Fatalf("nested fixture network: %t %v", made, err)
	}
	img, err := outer.ImageSave(ctx, []string{"registry:2.8.3"})
	if err != nil {
		t.Fatal(err)
	}
	load, err := mgr.ImageLoad(ctx, img, dockerclient.ImageLoadWithQuiet(true))
	img.Close()
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(io.Discard, load.Body)
	load.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	f := lifecycleServer(t, eng, builder.New(endpoint, true), true)
	if err := f.q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: f.uid, IsAdmin: true}); err != nil {
		t.Fatal(err)
	}
	op := issueAPIToken(t, f.q, f.uid, f.orgID, api.LevelOperator)
	t.Setenv("DOCKER_TLS_VERIFY", "1")
	t.Setenv("DOCKER_CERT_PATH", certs)
	config := t.TempDir()
	plugins := filepath.Join(config, "cli-plugins")
	if err := os.Mkdir(plugins, 0700); err != nil {
		t.Fatal(err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	buildx := filepath.Join(home, ".docker", "cli-plugins", "docker-buildx")
	if _, err := os.Stat(buildx); err != nil {
		t.Fatalf("fixture requires an installed Buildx plugin: %v", err)
	}
	if err := os.Symlink(buildx, filepath.Join(plugins, "docker-buildx")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_CONFIG", config)
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("BUILDX_CONFIG", t.TempDir())
	t.Setenv("BUILDX_BUILDER", "")
	nested := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "docker", append([]string{"--host", endpoint}, args...)...)
		b, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("nested docker %s: %v: %s", args[0], err, b)
		}
		return strings.TrimSpace(string(b))
	}
	nested("run", "-d", "--pull=never", "--name", "sources-registry", "-p", "127.0.0.1:5000:5000", "registry:2.8.3")
	arch, err := mgr.ServerVersion(ctx)
	if err != nil {
		t.Fatal(err)
	}
	gitURL, first, second := sourcesHTTPSRepository(t, ctx, arch.Arch)
	e := &linkEnv{h: f.Config.Handler}
	app, err := f.q.GetApplication(ctx, f.id)
	if err != nil {
		t.Fatal(err)
	}
	create := "/environments/" + i64(app.EnvironmentID) + "/git-apps"
	body := fmt.Sprintf(`{"name":"git-service","git_url":%q,"git_branch":"main","dockerfile_path":"Dockerfile","port":8080,"domain":"git.example.test","confirm":true}`, gitURL)
	if w := linkREST(e, op, "POST", create, strings.Replace(body, "git.example.test", app.Domain, 1)); w.Code != 409 {
		t.Fatalf("occupied host: HTTP %d", w.Code)
	}
	var gitApp api.GitAppCreated
	w := linkREST(e, op, "POST", create, body)
	if err := json.Unmarshal(w.Body.Bytes(), &gitApp); w.Code != 200 || err != nil || !gitApp.Created || gitApp.ID <= 0 {
		t.Fatalf("create: HTTP %d %v %s", w.Code, err, w.Body.String())
	}
	if services, err := mgr.ServiceList(ctx, swarm.ServiceListOptions{}); err != nil || len(services) != 0 {
		t.Fatalf("create touched nested Swarm: %v", err)
	}
	f.dep.SetMaxBuildsPerOrg(1)
	var firstDeploy api.DeployAccepted
	w = linkREST(e, f.write, "POST", "/apps/"+i64(gitApp.ID)+"/deploy", `{}`)
	if err := json.Unmarshal(w.Body.Bytes(), &firstDeploy); w.Code != 200 || err != nil || firstDeploy.DeploymentID <= 0 {
		t.Fatalf("first Git Deploy: HTTP %d %s", w.Code, w.Body.String())
	}
	if w := linkREST(e, f.write, "POST", "/apps/"+i64(f.id)+"/deploy", `{"tag":"not-accepted"}`); w.Code != 503 || w.Header().Get("Retry-After") == "" {
		t.Fatalf("queue admission did not refuse inline tag: HTTP %d", w.Code)
	}
	if after, err := f.q.GetApplication(ctx, f.id); err != nil || after.Image != app.Image || after.Tag != app.Tag {
		t.Fatal("queue refusal changed the saved image", err)
	}
	f.dep.Start(ctx)
	deployApp := func(id int64, verb string) db.Deployment {
		t.Helper()
		var out api.DeployAccepted
		w := linkREST(e, f.write, "POST", "/apps/"+i64(id)+"/"+verb, `{}`)
		if err := json.Unmarshal(w.Body.Bytes(), &out); w.Code != 200 || err != nil || out.DeploymentID <= 0 {
			t.Fatalf("%s HTTP %d %v %s", verb, w.Code, err, w.Body.String())
		}
		return waitSourceDeployment(t, ctx, f, out.DeploymentID)
	}
	get := func(id int64) api.AppSourceResult {
		t.Helper()
		w := linkREST(e, op, "GET", "/apps/"+i64(id)+"/source", "")
		var out api.AppSourceResult
		if err := json.Unmarshal(w.Body.Bytes(), &out); w.Code != 200 || err != nil || out.Revision == "" {
			t.Fatalf("read source: HTTP %d %v", w.Code, err)
		}
		return out
	}
	save := func(id int64, body string) {
		t.Helper()
		if w := linkREST(e, op, "PUT", "/apps/"+i64(id)+"/source", body); w.Code != 200 {
			t.Fatalf("save source: HTTP %d %s", w.Code, w.Body.String())
		}
	}
	one := waitSourceDeployment(t, ctx, f, firstDeploy.DeploymentID)
	if one.Version == nil || !strings.Contains(*one.Version, first) || strings.Contains(one.Log, "build --no-cache") {
		t.Fatal("normal first Git deploy has wrong commit or cache policy")
	}
	save(gitApp.ID, fmt.Sprintf(`{"source_type":"dockerfile","git_url":%q,"git_branch":"next","dockerfile_path":"Dockerfile","expected_revision":%q,"confirm":true}`, gitURL, get(gitApp.ID).Revision))
	two := deployApp(gitApp.ID, "deploy")
	if two.Version == nil || !strings.Contains(*two.Version, second) || *one.Version == *two.Version {
		t.Fatal("normal second Git deploy has wrong commit")
	}
	rebuild := deployApp(gitApp.ID, "rebuild")
	if rebuild.Version == nil || !strings.Contains(rebuild.Log, "build --no-cache") || !strings.Contains(*rebuild.Version, second) {
		t.Fatal("Git rebuild used wrong source or cache policy")
	}

	const repo = "127.0.0.1:5000/sources/app"
	const tag = "fixture"
	ref := repo + ":" + tag
	publish := func(d db.Deployment) {
		nested("tag", docker.BuildImageTag(gitApp.ID, d.ID), ref)
		nested("push", ref)
	}
	publish(one)
	save(f.id, fmt.Sprintf(`{"source_type":"image","image":%q,"tag":%q,"expected_revision":%q,"confirm":true}`, repo, tag, get(f.id).Revision))
	old := deployApp(f.id, "deploy")
	publish(two)
	if w := postForm(t, e.h, f.ui+"/rebuild", f.cookie, nil); !flashHas(w, "flash.ok.rebuild_queued") {
		t.Fatalf("legacy image rebuild: %s", flashText(w))
	}
	legacy := waitSourceDeployment(t, ctx, f, latestDeployment(t, f.q, f.id).ID)
	ordinary := deployApp(f.id, "deploy")
	if !strings.Contains(old.ImageTag, "@sha256:") || old.ImageTag == ordinary.ImageTag || legacy.ImageTag != ordinary.ImageTag || strings.Contains(legacy.Log, "--no-cache") {
		t.Fatalf("image paths differ: initial=%s legacy=%s ordinary=%s", old.ImageTag, legacy.ImageTag, ordinary.ImageTag)
	}
	t.Logf("confirmed two Git commits (%s, %s), no-cache rebuild, and two registry digests with the same tag", first, second)
}

func sourcesHTTPSRepository(t *testing.T, ctx context.Context, arch string) (string, string, string) {
	t.Helper()
	root, src := t.TempDir(), t.TempDir()
	repo := filepath.Join(root, "fixture.git")
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
		b, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("fixture git %s: %v: %s", args[0], err, b)
		}
		return strings.TrimSpace(string(b))
	}
	git("init", "-b", "main", repo)
	write := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(name, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(src, "main.go"), "package main\nimport \"time\"\nfunc main() { for { time.Sleep(time.Hour) } }\n")
	cmd := exec.CommandContext(ctx, "go", "build", "-o", filepath.Join(repo, "fixture"), filepath.Join(src, "main.go"))
	cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+arch, "CGO_ENABLED=0")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fixture process: %v: %s", err, b)
	}
	commit := func(ver string) string {
		write(filepath.Join(repo, "Dockerfile"), "FROM scratch\nCOPY fixture /fixture\nENTRYPOINT [\"/fixture\"]\nLABEL org.example.fixture="+ver+"\n")
		git("-C", repo, "add", "Dockerfile", "fixture")
		git("-C", repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "commit", "-m", ver)
		return git("-C", repo, "rev-parse", "--short=7", "HEAD")
	}
	first := commit("first")
	git("-C", repo, "switch", "-c", "next")
	second := commit("second")
	srv := httptest.NewTLSServer(&cgi.Handler{
		Path: filepath.Join(git("--exec-path"), "git-http-backend"),
		Env:  []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1"},
	})
	t.Cleanup(srv.Close)
	ca := filepath.Join(src, "ca.pem")
	write(ca, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})))
	t.Setenv("GIT_SSL_CAINFO", ca)
	return srv.URL + "/fixture.git", first, second
}

func waitSourceDeployment(t *testing.T, ctx context.Context, f runtimeFixture, id int64) db.Deployment {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	timer := time.NewTicker(100 * time.Millisecond)
	defer timer.Stop()
	for {
		d, err := f.q.GetDeployment(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		switch d.Status {
		case "done":
			return d
		case "error":
			t.Fatalf("deployment %d failed: %s\n%s", id, d.ErrorMessage, d.Log)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("deployment %d did not converge", id)
		case <-timer.C:
		}
	}
}
