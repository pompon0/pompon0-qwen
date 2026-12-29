package unixconn

import (
	"fmt"
	"net"
	"os"
	"strings"

	"github.com/pompon0/pompon0-qwen/utils"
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

// Abstract sockets lack filesystem permission checks. Require the peer to have
// the same UID as the socket owner.
func listenerOwner(listener *net.UnixListener, address net.UnixAddr) (utils.Option[uint32], error) {
	if !strings.HasPrefix(address.Name, "@") {
		return utils.None[uint32](), nil
	}
	raw, err := listener.SyscallConn()
	if err != nil {
		return utils.None[uint32](), fmt.Errorf("SyscallConn(abstract listener): %w", err)
	}
	var stat unix.Stat_t
	var statErr error
	if err := raw.Control(func(fd uintptr) { statErr = unix.Fstat(int(fd), &stat) }); err != nil {
		return utils.None[uint32](), fmt.Errorf("Control(abstract listener): %w", err)
	}
	if statErr != nil {
		return utils.None[uint32](), fmt.Errorf("Fstat(abstract listener): %w", statErr)
	}
	return utils.Some(stat.Uid), nil
}

func (peer Peer) verifyUID(uid uint32) error {
	raw, err := peer.conn.SyscallConn()
	if err != nil {
		return fmt.Errorf("SyscallConn(abstract socket peer): %w", err)
	}
	var cred *unix.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return fmt.Errorf("Control(abstract socket peer): %w", err)
	}
	if credErr != nil {
		return fmt.Errorf("GetsockoptUcred(abstract socket peer): %w", credErr)
	}
	if cred.Uid != uid {
		return fmt.Errorf("abstract socket peer UID %d differs from listener owner %d", cred.Uid, uid)
	}
	return nil
}
