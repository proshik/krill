package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/proshik/krill/internal/api"
)

func TestKrillCLINotificationsRejectInputBeforeNetwork(t *testing.T) {
	dir := t.TempDir()
	buildCLI(t, dir)
	var calls atomic.Int32
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"revision":5,"enabled":false,"disk_threshold":90,"memory_threshold":100}`))
	}))
	defer h.Close()
	command := func(ctx context.Context, args ...string) *exec.Cmd {
		c := exec.CommandContext(ctx, filepath.Join(dir, "krill-cli"), append([]string{"notifications"}, args...)...)
		c.Env = []string{"HOME=" + dir, "XDG_CONFIG_HOME=" + dir, "KRILL_SERVER=" + h.URL, "KRILL_TOKEN=synthetic-test-token"}
		return c
	}
	t.Run("interrupt an open pipe", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
		defer cancel()
		if err := command(ctx, "save", "--help").Run(); err != nil {
			t.Fatal(err)
		}
		c := command(ctx, "save")
		stdin, err := c.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		defer stdin.Close()
		if err = c.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if c.ProcessState == nil {
				_ = c.Process.Kill()
				_ = c.Wait()
			}
		}()
		if _, err = stdin.Write([]byte("{")); err != nil {
			t.Fatal(err)
		}
		// Leave the writer open and give the child time to enter its stdin read.
		<-time.After(200 * time.Millisecond)
		if err = c.Process.Signal(os.Interrupt); err != nil {
			t.Fatal(err)
		}
		if err = c.Wait(); ctx.Err() != nil || err == nil || c.ProcessState.ExitCode() < 0 {
			t.Fatalf("CLI did not handle interruption before EOF: %v", err)
		}
		if calls.Load() != 0 {
			t.Fatal("interrupted input reached the server")
		}
	})
	for _, flag := range []string{"revision", "disk-threshold", "memory-threshold", "enabled", "preview-only"} {
		t.Run(flag, func(t *testing.T) {
			args := []string{"save-infrastructure", "--revision", "4", "--disk-threshold", "90", "--memory-threshold", "100", "--enabled", "false"}
			if flag == "preview-only" {
				args = []string{"test", "--preview-only", "--preview-only=false"}
			} else {
				for i := 1; i < len(args); i += 2 {
					if args[i] == "--"+flag {
						args = append(args, args[i], args[i+1])
						break
					}
				}
			}
			before := calls.Load()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			out, err := command(ctx, args...).CombinedOutput()
			if err == nil || !strings.Contains(string(out), "may not be repeated") || calls.Load() != before {
				t.Fatalf("duplicate %s did not fail locally: %v (%s)", flag, err, out)
			}
		})
	}
}

func TestKrillCLINotificationsAgainstStock(t *testing.T) {
	f := newNotificationFixture(t, true, nil)
	f.seed(t, false)
	h := httptest.NewServer(f.h)
	defer h.Close()
	run := buildCLI(t, t.TempDir())
	readonly := issueAPIToken(t, f.q, f.userID, f.orgID, api.LevelRead)
	set := notificationJSON[api.NotificationSettings](t, notificationREST(f.h, false, readonly, "GET", "", nil), 200)
	var cli api.NotificationSettings
	if out := run(t, h.URL, readonly, "", 0, "notifications", "status"); json.Unmarshal(out, &cli) != nil || cli != set {
		t.Fatal("CLI and REST ordinary policy differ")
	}
	var preview api.NotificationPreview
	safe := notificationJSON[api.NotificationPreview](t, notificationREST(f.h, false, readonly, "GET", "/preview", nil), 200)
	if out := run(t, h.URL, readonly, "", 0, "notifications", "preview"); json.Unmarshal(out, &preview) != nil || preview != safe {
		t.Fatal("CLI and REST preview differ")
	}
	input := api.NotificationSave{Revision: set.Revision, NotificationPolicy: set.NotificationPolicy}
	input.NotifyDeploySuccess = true
	raw, _ := json.Marshal(input)
	run(t, h.URL, readonly, string(raw), 6, "notifications", "save")
	if out := run(t, h.URL, f.operator, string(raw), 0, "notifications", "save"); json.Unmarshal(out, &cli) != nil || cli.Revision != set.Revision+1 || !f.row(t).NotifyDeploySuccess {
		t.Fatal("operator CLI write did not persist")
	}
	run(t, h.URL, f.operator, "", 3, "notifications", "test")
}
