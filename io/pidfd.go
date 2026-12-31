package io

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// PIDFD owns a Linux process descriptor. The caller must close it.
type PIDFD struct {
	file *os.File
}

func (pid *PIDFD) Close() {
	_ = pid.file.Close()
}

// Exited reports whether the process has exited without waiting for it.
func (pid *PIDFD) Exited() (bool, error) {
	raw, err := pid.file.SyscallConn()
	if err != nil {
		return false, fmt.Errorf("SyscallConn(pidfd): %w", err)
	}
	var ready int
	var pollErr error
	if err := raw.Control(func(fd uintptr) {
		poll := [1]unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		for {
			ready, pollErr = unix.Poll(poll[:], 0)
			if pollErr != unix.EINTR {
				break
			}
		}
	}); err != nil {
		return false, fmt.Errorf("Control(pidfd): %w", err)
	}
	if pollErr != nil {
		return false, fmt.Errorf("Poll(pidfd): %w", pollErr)
	}
	return ready != 0, nil
}
