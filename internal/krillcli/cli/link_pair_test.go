package cli

import (
	"strings"
	"testing"
)

func TestLinkPairRefusesUnattendedInvocation(t *testing.T) {
	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"link", "pair"}, "two distinct named contexts"},
		{[]string{"link", "pair", "--relay-context", "relay", "--client-context", "client", "--peer-name", "client-a"}, "terminal"},
		{[]string{"--json", "link", "pair", "--relay-context", "relay", "--client-context", "client", "--peer-name", "client-a"}, "--json"},
	} {
		code, _, stderr, n := runCLI(t, nil, tt.args...)
		if code == 0 || n != 0 || !strings.Contains(stderr, tt.want) {
			t.Errorf("%v: exit %d, %d requests, error %q", tt.args, code, n, stderr)
		}
	}
}
