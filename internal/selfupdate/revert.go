package selfupdate

import (
	"path/filepath"
	"strings"
)

// revertScript returns the shell script the dead-man timer runs if the new
// binary never confirms its startup. It is one line of `; `-separated
// commands and every substituted value goes through shellQuote, so a path
// with a space or a quote in it cannot change what the script does.
//
// The first command makes a late firing harmless: ConfirmStartup removes the
// pending marker before it stops the timer, so a timer that could not be
// stopped finds no marker and exits without touching anything.
func revertScript(bin, runDir, unit string) string {
	pending := shellQuote(filepath.Join(runDir, pendingMarkerName))
	claim := shellQuote(filepath.Join(runDir, revertingMarkerName))
	failed := shellQuote(filepath.Join(runDir, revertFailedMarkerName))
	reverted := shellQuote(filepath.Join(runDir, revertedMarkerName))
	prev := shellQuote(bin + prevSuffix)
	qbin := shellQuote(bin)
	qunit := shellQuote(unit)
	return strings.Join([]string{
		"[ -e " + pending + " ] || exit 0",
		"umask 077",
		"exec 9>>" + shellQuote(filepath.Join(runDir, hostUpdateLock)),
		"flock 9 || exit 1",
		// The new process may have confirmed while the timer waited for the lock.
		"[ -e " + pending + " ] || exit 0",
		"mv -f " + pending + " " + claim + " || exit 1",
		"if [ ! -f " + prev + " ] || [ -L " + prev + " ] || [ -d " + qbin + " ] || ! mv -f " + prev + " " + qbin +
			"; then echo revert_failed >&2; mv -f " + claim + " " + failed + "; exit 1; fi",
		"mv -f " + claim + " " + reverted + " || exit 1",
		// A synchronous restart can wait for a process taking the same lock.
		"exec 9>&-",
		"systemctl reset-failed " + qunit,
		"systemctl restart " + qunit,
	}, "; ")
}

// shellQuote quotes s as a single POSIX shell word.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
