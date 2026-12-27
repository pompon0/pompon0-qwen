package terminal

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// VerifyStream checks the descriptor allowlist and reports whether it is a terminal.
// Other descriptor types require a security review before they can be allowed.
func VerifyStream(file *os.File) (isTerminal bool, err error) {
	conn, err := file.SyscallConn()
	if err != nil {
		return false, fmt.Errorf("SyscallConn(stream): %w", err)
	}
	var stat unix.Stat_t
	var statErr error
	var terminal, master bool
	if err := conn.Control(func(fd uintptr) {
		statErr = unix.Fstat(int(fd), &stat)
		if statErr == nil && stat.Mode&unix.S_IFMT == unix.S_IFCHR {
			terminal = IsTerminalFD(int(fd))
			if terminal {
				_, ptyErr := unix.IoctlGetInt(int(fd), unix.TIOCGPTN)
				master = ptyErr == nil
			}
		}
	}); err != nil {
		return false, fmt.Errorf("Control(stream): %w", err)
	}
	if statErr != nil {
		return false, fmt.Errorf("Fstat(stream): %w", statErr)
	}
	switch stat.Mode & unix.S_IFMT {
	case unix.S_IFREG, unix.S_IFIFO:
		return false, nil
	case unix.S_IFCHR:
		if uint64(stat.Rdev) == unix.Mkdev(1, 3) { // /dev/null
			return false, nil
		}
		if master {
			return false, errors.New("PTY master descriptors are unsupported")
		}
		if terminal {
			return true, nil
		}
	case unix.S_IFSOCK:
		return false, errors.New("socket descriptors are unsupported")
	}
	return false, fmt.Errorf("unsupported descriptor type (mode %#o)", stat.Mode&unix.S_IFMT)
}
