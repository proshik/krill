package selfupdate

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestShellQuote(t *testing.T) {
	cases := map[string]string{
		"":             `''`,
		"plain":        `'plain'`,
		"with space":   `'with space'`,
		"it's":         `'it'\''s'`,
		"$HOME;`x`":    "'$HOME;`x`'",
		"''":           `''\'''\'''`,
		"/run/krill-x": `'/run/krill-x'`,
	}
	for in, want := range cases {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestRevertScript_DefaultPaths(t *testing.T) {
	got := revertScript("/usr/local/bin/krill", "/run", "krill.service")
	want := `[ -e '/run/krill-update-pending' ] || exit 0; ` +
		`umask 077; exec 9>>'/run/krill-update.lock'; flock 9 || exit 1; ` +
		`[ -e '/run/krill-update-pending' ] || exit 0; ` +
		`mv -f '/run/krill-update-pending' '/run/krill-update-reverting' || exit 1; ` +
		`if [ ! -f '/usr/local/bin/krill.prev' ] || [ -L '/usr/local/bin/krill.prev' ] || [ -d '/usr/local/bin/krill' ] || ! mv -f '/usr/local/bin/krill.prev' '/usr/local/bin/krill'; then echo revert_failed >&2; ` +
		`mv -f '/run/krill-update-reverting' '/run/krill-update-revert-failed'; exit 1; fi; ` +
		`mv -f '/run/krill-update-reverting' '/run/krill-update-reverted' || exit 1; ` +
		`exec 9>&-; systemctl reset-failed 'krill.service'; ` +
		`systemctl restart 'krill.service'`
	if got != want {
		t.Errorf("revertScript() =\n%s\nwant\n%s", got, want)
	}
	// systemd may treat % as a specifier in a transient unit's ExecStart.
	if strings.Contains(shellQuote(got), "%") {
		t.Errorf("revert script contains a %% character: %s", got)
	}
}

func TestRevertScript_QuotesPaths(t *testing.T) {
	got := revertScript("/opt/it's here/krill", "/var/run dir", "krill.service")
	want := `[ -e '/var/run dir/krill-update-pending' ] || exit 0; ` +
		`umask 077; exec 9>>'/var/run dir/krill-update.lock'; flock 9 || exit 1; ` +
		`[ -e '/var/run dir/krill-update-pending' ] || exit 0; ` +
		`mv -f '/var/run dir/krill-update-pending' '/var/run dir/krill-update-reverting' || exit 1; ` +
		`if [ ! -f '/opt/it'\''s here/krill.prev' ] || [ -L '/opt/it'\''s here/krill.prev' ] || [ -d '/opt/it'\''s here/krill' ] || ! mv -f '/opt/it'\''s here/krill.prev' '/opt/it'\''s here/krill'; then echo revert_failed >&2; ` +
		`mv -f '/var/run dir/krill-update-reverting' '/var/run dir/krill-update-revert-failed'; exit 1; fi; ` +
		`mv -f '/var/run dir/krill-update-reverting' '/var/run dir/krill-update-reverted' || exit 1; ` +
		`exec 9>&-; systemctl reset-failed 'krill.service'; ` +
		`systemctl restart 'krill.service'`
	if got != want {
		t.Errorf("revertScript() =\n%s\nwant\n%s", got, want)
	}
}

// The script travels to systemd-run as a single `sh -c` argument, so the
// whole thing is quoted once more; pin that form too.
func TestRevertScript_QuotedForShell(t *testing.T) {
	got := shellQuote(revertScript("/usr/local/bin/krill", "/run", "krill.service"))
	want := `'[ -e '\''/run/krill-update-pending'\'' ] || exit 0; ` +
		`umask 077; exec 9>>'\''/run/krill-update.lock'\''; flock 9 || exit 1; ` +
		`[ -e '\''/run/krill-update-pending'\'' ] || exit 0; ` +
		`mv -f '\''/run/krill-update-pending'\'' '\''/run/krill-update-reverting'\'' || exit 1; ` +
		`if [ ! -f '\''/usr/local/bin/krill.prev'\'' ] || [ -L '\''/usr/local/bin/krill.prev'\'' ] || [ -d '\''/usr/local/bin/krill'\'' ] || ! mv -f '\''/usr/local/bin/krill.prev'\'' '\''/usr/local/bin/krill'\''; then echo revert_failed >&2; ` +
		`mv -f '\''/run/krill-update-reverting'\'' '\''/run/krill-update-revert-failed'\''; exit 1; fi; ` +
		`mv -f '\''/run/krill-update-reverting'\'' '\''/run/krill-update-reverted'\'' || exit 1; ` +
		`exec 9>&-; systemctl reset-failed '\''krill.service'\''; ` +
		`systemctl restart '\''krill.service'\'''`
	if got != want {
		t.Errorf("shellQuote(revertScript()) =\n%s\nwant\n%s", got, want)
	}
}

// Never fall back to the host's systemctl if a temporary mount is noexec.
func revertTestEnv(t *testing.T, dir string, commands ...string) []string {
	t.Helper()
	for _, name := range commands {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Skipf("requires %s", name)
		}
		if err := os.Symlink(path, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	return []string{"PATH=" + dir}
}

// runRevert executes the quoted script the way the timer does (a shell
// running `sh -c <script>`), with a shell function for systemctl that logs its
// arguments. It returns what systemctl was asked to do.
func runRevert(t *testing.T, bin, runDir string) string {
	t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not available")
	}
	fake := t.TempDir()
	log := filepath.Join(fake, "systemctl.log")
	stub := "systemctl() { echo \"$*\" >> " + shellQuote(log) + "; }; "
	cmd := exec.Command(sh, "-c", shellQuote(sh)+" -c "+shellQuote(stub+revertScript(bin, runDir, "krill.service")))
	cmd.Env = revertTestEnv(t, fake, "flock", "mv")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("revert script failed: %v: %s", err, out)
	}
	data, err := os.ReadFile(log)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(data)
}

func TestRevertScript_RunsInShell(t *testing.T) {
	base := filepath.Join(t.TempDir(), "it's a dir")
	binDir, runDir := filepath.Join(base, "bin"), filepath.Join(base, "run")
	for _, d := range []string{binDir, runDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	bin := filepath.Join(binDir, "krill")
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	read := func(path string) string {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	pending := filepath.Join(runDir, pendingMarkerName)
	reverted := filepath.Join(runDir, revertedMarkerName)

	t.Run("no pending marker leaves everything alone", func(t *testing.T) {
		write(bin, "new")
		write(bin+prevSuffix, "old")
		if calls := runRevert(t, bin, runDir); calls != "" {
			t.Errorf("systemctl calls = %q, want none", calls)
		}
		if got := read(bin); got != "new" {
			t.Errorf("bin = %q, want new", got)
		}
		if _, err := os.Stat(reverted); !os.IsNotExist(err) {
			t.Errorf("reverted marker written without a pending marker (stat err %v)", err)
		}
	})

	t.Run("pending marker reverts and restarts", func(t *testing.T) {
		write(bin, "new")
		write(bin+prevSuffix, "old")
		write(pending, "{}")
		calls := runRevert(t, bin, runDir)
		if want := "reset-failed krill.service\nrestart krill.service\n"; calls != want {
			t.Errorf("systemctl calls = %q, want %q", calls, want)
		}
		if got := read(bin); got != "old" {
			t.Errorf("bin = %q, want old", got)
		}
		if _, err := os.Stat(bin + prevSuffix); !os.IsNotExist(err) {
			t.Errorf("prev still present (stat err %v)", err)
		}
		if _, err := os.Stat(pending); !os.IsNotExist(err) {
			t.Errorf("pending marker still present (stat err %v)", err)
		}
		if got := read(reverted); got != "{}" {
			t.Errorf("reverted marker = %q, want %q", got, "{}")
		}
	})
}

func TestRevertFailureKeepsOperation(t *testing.T) {
	for _, fault := range []string{"missing", "rename"} {
		t.Run(fault, func(t *testing.T) {
			h := newHarness(t)
			if _, _, err := h.u.StartOperation(t.Context(), updateID, "install", testTag, testAdmission); err != nil {
				t.Fatal(err)
			}
			h.u.wg.Wait()
			shim := `systemctl() { echo unexpected-systemctl; }; `
			if fault == "missing" {
				if err := os.Remove(h.prev); err != nil {
					t.Fatal(err)
				}
			} else {
				shim += `mv() { if [ "$2" = ` + shellQuote(h.prev) + ` ]; then return 1; fi; command mv "$@"; }; `
			}
			cmd := exec.CommandContext(t.Context(), "sh", "-c", shim+revertScript(h.bin, h.runDir, testUnit))
			cmd.Env = revertTestEnv(t, t.TempDir(), "flock", "mv")
			if out, err := cmd.CombinedOutput(); err == nil || strings.Contains(string(out), "unexpected-systemctl") || !strings.Contains(string(out), "revert_failed") {
				t.Errorf("restore failure: err=%v output=%q", err, out)
			}
			candidate := nextProcess(t, h, testTag)
			candidate.ConfirmStartup(t.Context())
			failed := candidate.markerPath("krill-update-revert-failed")
			var m pendingMarker
			if err := readJSONMarker(failed, &m); err != nil || m.OperationID != updateID || markerExists(candidate.markerPath(revertedMarkerName)) {
				t.Fatalf("lost failure marker or reported replacement: %+v %v", m, err)
			}
			if op, err := candidate.Operation(updateID); err != nil || op.Status != "unknown" || op.Reason != "revert_failed" {
				t.Fatalf("failed restore: %+v %v", op, err)
			}
			if candidate.InstallerState() != InstallerWait || candidate.Rollback() != ErrPending {
				t.Fatal("unresolved restore did not fence new work")
			}
			if fault == "missing" {
				writeFile(t, h.prev, oldContent)
			}
			lock, err := lockHostUpdates(h.runDir)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			if err := os.Rename(h.prev, h.bin); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(failed, candidate.markerPath(revertedMarkerName)); err != nil {
				t.Fatal(err)
			}
			lock.Close()
			if calls := runRevert(t, h.bin, h.runDir); calls != "" {
				t.Fatalf("second restore: %s", calls)
			}
			restored := nextProcess(t, h, testCurrent)
			restored.ConfirmStartup(t.Context())
			if op, err := restored.Operation(updateID); err != nil || op.Status != "reverted" || op.Reason != "" {
				t.Fatalf("after repair: %+v %v", op, err)
			}
			if err := restored.Start(testTag); err != nil {
				t.Fatalf("still blocked after repair: %v", err)
			}
			restored.wg.Wait()
		})
	}
}
