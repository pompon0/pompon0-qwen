// Package io provides context-cancellable I/O on sockets, pipes, and FIFOs.
// Descriptors register with a shared readiness poller when created or imported.
// Callers must close them explicitly.
package io

import (
	"fmt"
	"math"

	"golang.org/x/sys/unix"
)

// duplicateNonblocking keeps the caller's descriptor open and never changes
// O_NONBLOCK, which is shared by the original and the duplicate.
func duplicateNonblocking(descriptor int) (int, error) {
	if descriptor < 0 || descriptor > math.MaxInt32 {
		return -1, fmt.Errorf("invalid descriptor %d: %w", descriptor, unix.EBADF)
	}
	duplicate, err := unix.FcntlInt(uintptr(descriptor), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("FcntlInt(F_DUPFD_CLOEXEC): %w", err)
	}
	flags, err := unix.FcntlInt(uintptr(duplicate), unix.F_GETFL, 0)
	if err != nil {
		_ = unix.Close(duplicate)
		return -1, fmt.Errorf("FcntlInt(F_GETFL): %w", err)
	}
	if flags&unix.O_NONBLOCK == 0 {
		_ = unix.Close(duplicate)
		return -1, fmt.Errorf("descriptor %d must be nonblocking", descriptor)
	}
	return duplicate, nil
}
