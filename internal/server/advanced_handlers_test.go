package server_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

var revisionInput = regexp.MustCompile(`name="expected_revision" value="([0-9a-f]{64})"`)

func readDraftRevision(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	matches := revisionInput.FindAllStringSubmatch(rec.Body.String(), -1)
	if rec.Code != 200 || len(matches) != 1 {
		t.Fatalf("expected one revision in form (HTTP %d, got %d)", rec.Code, len(matches))
	}
	return matches[0][1]
}

func formRevision(t *testing.T, h http.Handler, base string, cookie *http.Cookie, tab string) string {
	t.Helper()
	return readDraftRevision(t, getWithCookie(t, h, base+"?tab="+tab, cookie))
}

func TestPanelDraftRequiresRevision(t *testing.T) {
	s := newShareEnv(t)
	for _, verb := range []string{"advanced", "env"} {
		current := formRevision(t, s.h, s.webURL, s.cookie, verb)
		foreign := formRevision(t, s.h, s.apiURL, s.cookie, verb)
		for _, rev := range [][]string{nil, {"bad"}, {foreign}, {current, current}, {" " + current}} {
			form := url.Values{"expected_revision": rev, "replicas": {"4"}, "restart_condition": {"any"}, "env": {"A=canary"}}
			rec := postForm(t, s.h, s.webURL+"/"+verb, s.cookie, form)
			if rec.Code != 303 || !hasErrFlash(rec) || !strings.Contains(flashText(rec), "Reload") {
				t.Errorf("%s failed to reject invalid revision", verb)
			}
		}
	}
	a, err := s.q.GetApplication(t.Context(), s.webID)
	if err != nil || a.Replicas != 1 || a.EnvText != "" {
		t.Fatal("invalid revision changed settings", err)
	}
}

func TestPanelDraftHealthcheck(t *testing.T) {
	f := runtimeServer(t)
	h := f.Config.Handler
	rev := formRevision(t, h, f.ui, f.cookie, "settings")
	for field, value := range map[string]string{"healthcheck_cmd": "canary\ncheck", "healthcheck_interval": "-1s", "healthcheck_timeout": "10us", "healthcheck_start_period": "bad", "healthcheck_retries": "2147483648"} {
		form := url.Values{"expected_revision": {rev}, "replicas": {"3"}, "restart_condition": {"any"}, "healthcheck_cmd": {"probe"}}
		form.Set(field, value)
		rec := postForm(t, h, f.ui+"/advanced", f.cookie, form)
		if !hasErrFlash(rec) || strings.Contains(flashText(rec), "canary") || f.revision(t) != rev {
			t.Fatal("invalid healthcheck was not rejected atomically", field)
		}
	}
	f.request(t, f.operator, "healthcheck", draft(rev, `"command":"probe","start_period":"9223372036854775807ns"`), 400)
	f.request(t, f.operator, "healthcheck", draft(rev, `"command":"probe","interval":"5s","retries":4`), 200)
	f.request(t, f.operator, "healthcheck", draft(f.revision(t), `"timeout":"2s"`), 200)
	a, err := f.q.GetApplication(t.Context(), f.id)
	if err != nil || a.HealthcheckRetries == nil || *a.HealthcheckRetries != 4 {
		t.Fatal("API omission cleared retries", err)
	}
	for _, cmd := range []string{"probe", ""} {
		form := url.Values{"expected_revision": {formRevision(t, h, f.ui, f.cookie, "settings")}, "replicas": {"1"}, "restart_condition": {"any"}, "healthcheck_cmd": {cmd}, "healthcheck_interval": {"3s"}, "healthcheck_retries": {""}}
		if rec := postForm(t, h, f.ui+"/advanced", f.cookie, form); rec.Code != 303 || hasErrFlash(rec) {
			t.Fatal("healthcheck clear refused")
		}
		a, err = f.q.GetApplication(t.Context(), f.id)
		if err != nil || a.HealthcheckRetries != nil || a.HealthcheckTimeout != nil || (a.HealthcheckCmd == nil) != (cmd == "") || (a.HealthcheckInterval == nil) != (cmd == "") {
			t.Fatal("full form did not clear timing fields", err)
		}
	}
}

// TestSaveAdvancedInvalidMemoryFlash verifies that an invalid memory limit is
// rejected with an err flash + 303 and leaves the app row unchanged.
func TestSaveAdvancedInvalidMemoryFlash(t *testing.T) {
	h, q, orgSvc := newServer(t)
	ctx := context.Background()
	base, cookie, appID := domainFixture(t, h, q, orgSvc, "adv-mem.example.com")

	rec := postForm(t, h, base+"/advanced", cookie, url.Values{
		"expected_revision": {formRevision(t, h, base, cookie, "advanced")},
		"memory_limit":      {"abc"},
		"replicas":          {"1"},
		"restart_condition": {"any"},
	})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("invalid memory want 303, got %d body: %s", rec.Code, rec.Body.String())
	}
	if !hasErrFlash(rec) {
		t.Fatalf("invalid memory want err flash, got %q", flashCookieValue(rec))
	}

	a, err := q.GetApplication(ctx, appID)
	if err != nil {
		t.Fatalf("GetApplication: %v", err)
	}
	if a.MemoryLimit != nil {
		t.Errorf("MemoryLimit want nil (unchanged), got %q", *a.MemoryLimit)
	}
}

// TestSaveAdvancedValid verifies that a valid form persists all advanced fields.
func TestSaveAdvancedValid(t *testing.T) {
	h, q, orgSvc := newServer(t)
	ctx := context.Background()
	base, cookie, appID := domainFixture(t, h, q, orgSvc, "adv-ok.example.com")

	rec := postForm(t, h, base+"/advanced", cookie, url.Values{
		"expected_revision":    {formRevision(t, h, base, cookie, "advanced")},
		"command":              {"start-dev"},
		"predeploy_command":    {"  ./migrate --safe  "},
		"replicas":             {"2"},
		"memory_limit":         {"256m"},
		"cpu_limit":            {"0.5"},
		"restart_condition":    {"on-failure"},
		"restart_max_attempts": {"3"},
		"healthcheck_cmd":      {"curl -f http://localhost/ || exit 1"},
		"healthcheck_interval": {"30s"},
	})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("valid advanced want 303, got %d body: %s", rec.Code, rec.Body.String())
	}

	a, err := q.GetApplication(ctx, appID)
	if err != nil {
		t.Fatalf("GetApplication: %v", err)
	}
	if a.Command == nil || *a.Command != "start-dev" {
		t.Errorf("Command want %q, got %v", "start-dev", a.Command)
	}
	if a.PredeployCommand != "./migrate --safe" {
		t.Fatalf("predeploy command not persisted: %q", a.PredeployCommand)
	}
	if a.MemoryLimit == nil || *a.MemoryLimit != "256m" {
		t.Errorf("MemoryLimit want %q, got %v", "256m", a.MemoryLimit)
	}
	if a.CpuLimit == nil || *a.CpuLimit != "0.5" {
		t.Errorf("CpuLimit want %q, got %v", "0.5", a.CpuLimit)
	}
	if a.Replicas != 2 {
		t.Errorf("Replicas want 2, got %d", a.Replicas)
	}
	if a.RestartCondition != "on-failure" {
		t.Errorf("RestartCondition want %q, got %q", "on-failure", a.RestartCondition)
	}
	if a.RestartMaxAttempts != 3 {
		t.Errorf("RestartMaxAttempts want 3, got %d", a.RestartMaxAttempts)
	}
	if a.HealthcheckCmd == nil || !strings.Contains(*a.HealthcheckCmd, "curl") {
		t.Errorf("HealthcheckCmd want to contain %q, got %v", "curl", a.HealthcheckCmd)
	}
	if a.HealthcheckInterval == nil || *a.HealthcheckInterval != "30s" {
		t.Errorf("HealthcheckInterval want %q, got %v", "30s", a.HealthcheckInterval)
	}
}
