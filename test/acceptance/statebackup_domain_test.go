//go:build acceptance

package acceptance

import (
	"fmt"
	"net/url"
	"testing"
)

func (b *sbk) exposeApp(t *testing.T, ev *Evidence) {
	t.Helper()
	b.post(t, ev, fmt.Sprintf("%s/domains/%d/exposure", b.appPath(), b.domainID), url.Values{"exposed": {"on"}, "paths": {""}})
}
