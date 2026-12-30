package builder

import (
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestGitBuildStaysOnOrigin(t *testing.T) {
	var visits atomic.Int64
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		visits.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer other.Close()
	var originVisits atomic.Int64
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originVisits.Add(1)
		http.Redirect(w, r, other.URL+r.URL.RequestURI(), http.StatusFound)
	}))
	defer origin.Close()
	for _, rewrite := range []bool{false, true} {
		if rewrite {
			t.Setenv("GIT_CONFIG_COUNT", "1")
			t.Setenv("GIT_CONFIG_KEY_0", "url."+other.URL+".insteadOf")
			t.Setenv("GIT_CONFIG_VALUE_0", origin.URL)
		}
		_, err := New("", true).Build(t.Context(), BuildRequest{GitURL: origin.URL + "/fixture.git"}, io.Discard)
		if err == nil || visits.Load() != 0 {
			t.Fatalf("clone error = %v, redirected requests = %d", err, visits.Load())
		}
	}
	if originVisits.Load() != 2 {
		t.Fatalf("origin requests = %d, want 2", originVisits.Load())
	}
}

func TestGitBuildDoesNotUseAmbientNetrc(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, ".netrc"), []byte("machine 127.0.0.1 login fixture password fixture-only\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	var visits, withAuth atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		visits.Add(1)
		if r.Header.Get("Authorization") != "" {
			withAuth.Add(1)
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="fixture"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	_, err := New("", true).Build(t.Context(), BuildRequest{GitURL: srv.URL + "/fixture.git"}, io.Discard)
	if err == nil || visits.Load() == 0 || withAuth.Load() != 0 {
		t.Fatalf("bare clone should not send user-home credentials: visits=%d with authorization=%d error=%v", visits.Load(), withAuth.Load(), err)
	}
}

func TestGitBuildChecksPhysicalDockerfile(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "HOME="+home)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v: %s", args[0], err, out)
		}
		return strings.TrimSpace(string(out))
	}
	repo := filepath.Join(root, "fixture.git")
	git(root, "init", "-b", "main", repo)
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("FROM scratch\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repo, "Dockerfile")); err != nil {
		t.Fatal(err)
	}
	git(repo, "add", "Dockerfile")
	git(repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "commit", "-m", "fixture")
	srv := httptest.NewServer(&cgi.Handler{
		Path: filepath.Join(git(root, "--exec-path"), "git-http-backend"),
		Env:  []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1"},
	})
	defer srv.Close()
	bin := t.TempDir()
	called := filepath.Join(bin, "called")
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\ntouch \"$DOCKER_SOURCE_TEST_MARKER\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_SOURCE_TEST_MARKER", called)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	res, err := New("", true).Build(t.Context(), BuildRequest{GitURL: srv.URL + "/fixture.git", ImageTag: "fixture:test"}, io.Discard)
	if err == nil || res.Commit == "" {
		t.Fatalf("want successful clone followed by containment refusal; result=%+v err=%v", res, err)
	}
	if _, err := os.Stat(called); !os.IsNotExist(err) {
		t.Fatalf("Docker invoked for out-of-context Dockerfile: %v", err)
	}
}
