package unixconn

import (
	"fmt"
	"net"
	"os"

	"golang.org/x/sys/unix"
)

// Peer exposes the identity of the process that connected to the server.
type Peer struct {
	conn *net.UnixConn
}

// Process returns the peer credentials and a PID descriptor owned by the caller.
func (peer Peer) Process() (unix.Ucred, *os.File, error) {
	raw, err := peer.conn.SyscallConn()
	if err != nil {
		return unix.Ucred{}, nil, fmt.Errorf("SyscallConn(peer): %w", err)
	}
	var credentials unix.Ucred
	var pidFD int
	var sockErr error
	if err := raw.Control(func(fd uintptr) {
		cred, err := unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
		if err != nil {
			sockErr = fmt.Errorf("Getsockopt(SO_PEERCRED): %w", err)
			return
		}
		credentials = *cred
		pidFD, err = unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_PEERPIDFD)
		if err != nil {
			sockErr = fmt.Errorf("Getsockopt(SO_PEERPIDFD): %w", err)
		}
	}); err != nil {
		return unix.Ucred{}, nil, fmt.Errorf("Control(peer): %w", err)
	}
	if sockErr != nil {
		return unix.Ucred{}, nil, sockErr
	}
	return credentials, os.NewFile(uintptr(pidFD), "socket peer pidfd"), nil
}
