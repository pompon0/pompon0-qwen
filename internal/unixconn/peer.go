package unixconn

import (
	"strings"

	qio "github.com/pompon0/pompon0-qwen/io"
	"github.com/pompon0/pompon0-qwen/utils"
	"golang.org/x/sys/unix"
)

// Peer exposes the identity of the process that connected to the server.
type Peer struct {
	conn *qio.UnixConn
}

// Process returns the peer credentials and a PID descriptor owned by the caller.
func (peer Peer) Process() (unix.Ucred, *qio.PIDFD, error) {
	credentials, err := peer.conn.PeerCredentials()
	if err != nil {
		return unix.Ucred{}, nil, err
	}
	pidFD, err := peer.conn.PeerPID()
	if err != nil {
		return unix.Ucred{}, nil, err
	}
	return credentials, pidFD, nil
}

// Abstract sockets lack filesystem permission checks. Require the peer to have
// the same UID as the socket owner.
func listenerOwner(listener *qio.UnixListener) (utils.Option[uint32], error) {
	if !strings.HasPrefix(listener.Addr().String(), "@") {
		return utils.None[uint32](), nil
	}
	uid, err := listener.OwnerUID()
	if err != nil {
		return utils.None[uint32](), err
	}
	return utils.Some(uid), nil
}
