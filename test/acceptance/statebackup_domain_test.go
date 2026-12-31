//go:build acceptance

package acceptance

import (
	"fmt"
	"net/url"
	"regexp"
	"testing"
)

func (b *sbk) exposeApp(t *testing.T, ev *Evidence) {
	t.Helper()
	path := fmt.Sprintf("%s/domains/%d/exposure", b.appPath(), b.domainID)
	page, err := b.client.Get(b.ctx, b.appPath()+"?tab=domains")
	must(t, err, "read current domain form")
	form := regexp.MustCompile(`(?s)<form\b[^>]*action="` + regexp.QuoteMeta(path) + `"[^>]*>(.*?)</form>`).FindStringSubmatch(page.Body)
	if page.Status != 200 || len(form) != 2 {
		t.Fatalf("missing exposure form (HTTP %d)", page.Status)
	}
	host := regexp.MustCompile(`name="host" value="([A-Za-z0-9.-]+)"`).FindStringSubmatch(form[1])
	revision := regexp.MustCompile(`name="expected_revision" value="([0-9a-f]{64})"`).FindStringSubmatch(form[1])
	if len(host) != 2 || len(revision) != 2 {
		t.Fatal("missing exposure target and revision")
	}
	b.postOK(t, ev, path, url.Values{"host": {host[1]}, "expected_revision": {revision[1]}, "exposed": {"true"}}, "domain settings saved")
}
