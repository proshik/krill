package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func TestProvisionRequests(t *testing.T) {
	for _, tc := range []struct {
		args                []string
		path, body, receipt string
	}{
		{[]string{"create-database", "Ops é/prod%2F", "store", "--db-server", "main"},
			"/environments/Ops%20%C3%A9/prod%252F/databases", `{"name":"store","server":"main"}`,
			`{"id":1,"name":"store","db_name":"store","username":"store","server":"main","created":false}`},
		{[]string{"create-app", "p/e", "app", "--image", "nginx", "--port", "080"},
			"/environments/p/e/apps", `{"name":"app","image":"nginx","port":80}`,
			`{"id":2,"path":"p/e/app","domain":"app.example.test","created":true}`},
		{[]string{"add-domain", "p/e/domains", "app.example.test", "--path", "/a,b", "--path", "/hook", "--exposed=false"},
			"/apps/p/e/domains/domains", `{"host":"app.example.test","paths":["/a,b","/hook"]}`,
			`{"id":3,"host":"app.example.test","tls":true,"exposed":false,"paths":["/a,b","/hook"],"primary":false,"created":true}`},
		{[]string{"add-domain", "7", "app.example.test", "--path", "/", "--tls=false"},
			"/apps/7/domains", `{"host":"app.example.test","paths":["/"],"tls":false}`,
			`{"id":3,"host":"app.example.test","tls":false,"exposed":false,"paths":[],"primary":false,"created":true}`},
		{[]string{"link-database", "7", "FILES_KEY", "--db-server", "files", "--field", "secret_key"},
			"/apps/7/db-links", `{"var":"FILES_KEY","server":"files","field":"secret_key"}`,
			`{"id":4,"var":"FILES_KEY","target":"files","field":"secret_key","created":true}`},
	} {
		t.Run(tc.args[0], func(t *testing.T) {
			code, out, stderr, n := runCLI(t, func(w http.ResponseWriter, r *http.Request) {
				b, err := io.ReadAll(r.Body)
				var got, want any
				if err != nil || r.Method != "POST" || r.URL.RequestURI() != "/api/v1"+tc.path || json.Unmarshal(b, &got) != nil || json.Unmarshal([]byte(tc.body), &want) != nil || !reflect.DeepEqual(got, want) {
					t.Errorf("unexpected request %s %s: %s", r.Method, r.URL.RequestURI(), b)
				}
				writeJSON(w, 200, tc.receipt)
			}, tc.args...)
			if code != 0 || stderr != "" || !json.Valid([]byte(out)) || n != 1 {
				t.Errorf("exit %d, %d requests, output %q, error %q", code, n, out, stderr)
			}
		})
	}
}

func TestProvisionInvalidArgumentsNeverWrite(t *testing.T) {
	for _, args := range [][]string{
		{"create-app", "p/e", "bot", "--image", "nginx", "--port", "65536"},
		{"create-app", "p/e", "bot", "--image", "nginx", "--port", "80", "--exposed"},
		{"create-app", "p/e", "bot", "--image", "nginx", "--port", "80", "--tls=false"},
		{"create-app", "p/e", "bot", "--image", "nginx", "--port", "80", "--domain="},
		{"create-app", "p/e", "bot", "--image", "nginx", "--port", "80", "--tag="},
		{"create-app", "p/e", "bot", "--image", "nginx", "--port", "80", "--domain", "bot.example.test", "--exposed", "--tag", "--path=/hook"},
		{"create-app", "p/e", "bot", "--port", "80", "--domain", "bot.example.test", "--exposed", "--image", "--tls"},
		{"add-domain", "7", "a.example.test", "--exposed", "--path", "/hook", "--path", "//"},
		{"add-domain", "7", "a.example.test", "--exposed", "--path", "/hook", "--path", "/"},
		{"link-database", "7", "DB", "--database", "store\xff"},
		{"create-database", "p/../e", "store", "--db-server", "main"},
		{"create-database", "p/..", "store", "--db-server", "main"},
		{"create-database", " p/e", "store", "--db-server", "main"},
		{"create-database", "p/e", "store"},
		{"add-domain", "", "a.example.test"},
		{"add-domain", "p/e", "a.example.test"},
		{"add-domain", "7", "a.example.test", "--exposed", "--path="},
		{"add-domain", "7", "a.example.test", "--exposed", "--path", "/a\n/"},
		{"link-database", "7", "DB"},
		{"link-database", "7", "DB", "--database", "store", "--db-server", "cache"},
	} {
		code, out, _, n := runCLI(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(400) }, args...)
		if code != 2 || out != "" || n != 0 {
			t.Errorf("%q: exit %d, stdout %q, %d requests", args, code, out, n)
		}
	}
}

func TestProvisionDoesNotPrintUntrustedReplies(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		exit   int
	}{
		{200, `{"id":1,"var":"DB","target":"cache","field":"url","created":true,"value":"private-canary"}`, 4},
		{200, `{"id":1,"created":true}`, 4},
		{200, `{"id":1,"var":"DB","target":"cache","field":"url"}`, 4},
		{200, `{"id":1,"var":"DB","target":"cache","field":"url","created":true} {}`, 4},
		{307, `private-canary`, 4},
		{409, `{"code":"conflict","message":"private-canary","request_id":"private-canary"}`, 3},
		{423, `{"code":"ingress_gateway_locked","message":"private-canary"}`, 2},
		{502, `private-canary`, 4},
	} {
		code, out, stderr, n := runCLI(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "/private-canary")
			writeJSON(w, tc.status, tc.body)
		}, "link-database", "7", "DB", "--db-server", "cache", "--json")
		if n != 1 || code != tc.exit || out != "" || stderr == "" || strings.Contains(stderr, "private-canary") {
			t.Errorf("HTTP %d: exit %d, stdout %q, stderr %q, requests %d", tc.status, code, out, stderr, n)
		}
	}
}
