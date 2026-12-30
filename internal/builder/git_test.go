package builder

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestGitBuildWithUnwritableHome(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nif [ \"$1\" != -C ]; then printf 'FROM scratch\\n' > Dockerfile; fi\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	// Exercise the child environment and filesystem while the build is live.
	const probe = `#!/bin/sh
set -eu
test "$DOCKER_CONTEXT" = fixture
test "$DOCKER_HOST" = unix:///run/fixture.sock
for context do :; done
state=${BUILDX_CONFIG:-${DOCKER_CONFIG:-$HOME/.docker}/buildx}
mkdir -p "$state"
case "$state/" in "$context/"*) exit 2;; esac
if [ -z "$OPERATOR_STATE" ]; then
  find "$state" -prune -perm 0700 -print | grep -q .
fi
touch "$state/marker"
printf %s "$state" > "$REPORT"
exit "$RESULT"
`
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(probe), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("DOCKER_CONTEXT", "fixture")
	blocked := filepath.Join(bin, "git") // A file prevents writes even as root.
	home, config, buildx := t.TempDir(), t.TempDir(), t.TempDir()
	for _, tc := range []struct{ name, home, config, buildx, builder, result, want string }{
		{"default", blocked, "", "", "", "0", ""},
		{"failed build", blocked, "", "", "", "1", ""},
		{"docker config", blocked, config, "", "", "0", filepath.Join(config, "buildx")},
		{"buildx config", blocked, "", buildx, "", "0", buildx},
		{"named builder", home, "", "", "custom", "0", filepath.Join(home, ".docker", "buildx")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := filepath.Join(t.TempDir(), "report")
			t.Setenv("REPORT", report)
			t.Setenv("RESULT", tc.result)
			t.Setenv("HOME", tc.home)
			t.Setenv("DOCKER_CONFIG", tc.config)
			t.Setenv("BUILDX_CONFIG", tc.buildx)
			t.Setenv("BUILDX_BUILDER", tc.builder)
			t.Setenv("OPERATOR_STATE", tc.want)
			var log bytes.Buffer
			req := BuildRequest{GitURL: "http://127.0.0.1/repo", ImageTag: "fixture:test"}
			_, err := New("unix:///run/fixture.sock", true).Build(t.Context(), req, &log)
			if (err != nil) != (tc.result != "0") {
				t.Fatalf("build: %v\n%s", err, log.String())
			}
			state, err := os.ReadFile(report)
			if err != nil {
				t.Fatalf("%v\n%s", err, log.String())
			}
			if tc.want == "" {
				if _, err := os.Stat(string(state)); !os.IsNotExist(err) {
					t.Fatalf("temporary state not removed: %s (%v)", state, err)
				}
			} else if _, err := os.Stat(filepath.Join(tc.want, "marker")); err != nil {
				t.Fatalf("operator state not preserved: %v", err)
			}
		})
	}
}
