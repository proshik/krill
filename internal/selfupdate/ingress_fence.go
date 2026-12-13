package selfupdate

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

const hostUpdateRunDir = "/run"

func lockHostUpdates(dir string) (*os.File, error) {
	path := filepath.Join(dir, "krill-update.lock")
	fd, err := unix.Open(path, unix.O_CREAT|unix.O_RDWR|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0600)
	if err != nil {
		return nil, fmt.Errorf("cannot open managed update lock: %w", err)
	}
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil || stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Mode&0777 != 0600 || stat.Uid != uint32(os.Geteuid()) || stat.Nlink != 1 {
		_ = unix.Close(fd)
		return nil, errors.New("cannot verify managed update lock")
	}
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = unix.Close(fd)
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, ErrJobRunning
		}
		return nil, fmt.Errorf("cannot reserve managed updates: %w", err)
	}
	return os.NewFile(uintptr(fd), path), nil
}

// ReserveHostUpdates excludes new managed updates and rollbacks in this installation.
// Its caller must also rule out already scheduled systemd actors before cutover.
func ReserveHostUpdates() (*os.File, error) {
	lock, err := lockHostUpdates(hostUpdateRunDir)
	if err != nil {
		return nil, err
	}
	for _, name := range []string{pendingMarkerName, rolledbackMarkerName, revertedMarkerName} {
		if _, err := os.Lstat(filepath.Join(hostUpdateRunDir, name)); !errors.Is(err, os.ErrNotExist) {
			_ = lock.Close()
			return nil, ErrPending
		}
	}
	return lock, nil
}
