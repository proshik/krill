package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

func openLinkTerminal() (*os.File, error) {
	refusal := errors.New("Link changes require a foreground local terminal with stdin, stdout and stderr attached")
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, refusal
	}
	group := unix.Getpgrp()
	var dev uint64
	for i, f := range []*os.File{tty, os.Stdin, os.Stdout, os.Stderr} {
		fd := int(f.Fd())
		pgid, err := unix.IoctlGetInt(fd, unix.TIOCGPGRP)
		var st unix.Stat_t
		if err != nil || pgid != group || unix.Fstat(fd, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFCHR || (i > 1 && uint64(st.Rdev) != dev) {
			_ = tty.Close()
			return nil, refusal
		}
		if i == 1 {
			dev = uint64(st.Rdev)
		}
	}
	return tty, nil
}

func confirmLink(ctx context.Context, tty *os.File, preview string) error {
	challenge := rand.Text()[:8]
	if _, err := fmt.Fprintf(tty, "%s\nType %s to confirm: ", preview, challenge); err != nil {
		return errors.New("could not display Link confirmation")
	}
	// Darwin cannot poll the /dev/tty alias; poll the terminal stdin verified above.
	fd := int(os.Stdin.Fd())
	fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	var buf [64]byte
	var reply []byte
	for ctx.Err() == nil {
		if n, err := unix.Poll(fds, 100); errors.Is(err, unix.EINTR) || n == 0 && err == nil {
			continue
		} else if err != nil || fds[0].Revents != unix.POLLIN {
			break
		}
		n, err := unix.Read(fd, buf[:])
		if errors.Is(err, unix.EINTR) || errors.Is(err, unix.EAGAIN) {
			continue
		}
		if err != nil || n == 0 || len(reply)+n > len(buf) {
			break
		}
		reply = append(reply, buf[:n]...)
		if bytes.IndexByte(reply, '\n') >= 0 {
			if ctx.Err() == nil && bytes.Equal(bytes.TrimSuffix(reply, []byte("\n")), []byte(challenge)) {
				return nil
			}
			break
		}
	}
	return errors.New("Link change not confirmed")
}
