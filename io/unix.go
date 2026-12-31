package io

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"

	"github.com/pompon0/pompon0-qwen/utils"
	"golang.org/x/sys/unix"
)

// UnixConn owns a Unix socket and exposes cancellable byte and message I/O.
type UnixConn struct {
	file      *file
	network   string
	connected bool
}

// DialUnix connects a fresh Unix socket using the caller's context.
// If the listener's queue is full, DialUnix returns EAGAIN without retrying.
func DialUnix(ctx context.Context, network string, local utils.Option[net.UnixAddr], remote net.UnixAddr) (*UnixConn, error) {
	var kind int
	switch network {
	case "unix":
		kind = unix.SOCK_STREAM
	case "unixgram":
		kind = unix.SOCK_DGRAM
	case "unixpacket":
		kind = unix.SOCK_SEQPACKET
	default:
		return nil, net.UnknownNetworkError(network)
	}
	source := utils.None[unix.Sockaddr]()
	if addr, ok := local.Get(); ok && addr.Name != "" {
		source = utils.Some[unix.Sockaddr](&unix.SockaddrUnix{Name: addr.Name})
	}
	if remote.Name == "" {
		return nil, &net.AddrError{Err: "missing address", Addr: remote.Name}
	}
	file, err := dialSocket(ctx, unix.AF_UNIX, kind, source, &unix.SockaddrUnix{Name: remote.Name})
	if err != nil {
		return nil, fmt.Errorf("DialUnix(%s): %w", remote.Name, err)
	}
	return &UnixConn{file: file, network: network, connected: true}, nil
}

// UnixConnFromFD duplicates a nonblocking Unix connection or datagram socket.
// The caller retains ownership of the original descriptor.
func UnixConnFromFD(descriptor int) (*UnixConn, error) {
	duplicate, err := duplicateNonblocking(descriptor)
	if err != nil {
		return nil, err
	}
	network, connected, err := unixConnection(duplicate)
	if err != nil {
		_ = unix.Close(duplicate)
		return nil, err
	}
	file, err := newFile(duplicate)
	if err != nil {
		return nil, err
	}
	return &UnixConn{file: file, network: network, connected: connected}, nil
}

func unixSocketNetwork(descriptor int) (string, error) {
	family, err := unix.GetsockoptInt(descriptor, unix.SOL_SOCKET, unix.SO_DOMAIN)
	if err != nil {
		return "", fmt.Errorf("GetsockoptInt(SO_DOMAIN): %w", err)
	}
	if family != unix.AF_UNIX {
		return "", fmt.Errorf("descriptor %d is not a Unix socket", descriptor)
	}
	kind, err := unix.GetsockoptInt(descriptor, unix.SOL_SOCKET, unix.SO_TYPE)
	if err != nil {
		return "", fmt.Errorf("GetsockoptInt(SO_TYPE): %w", err)
	}
	switch kind {
	case unix.SOCK_STREAM:
		return "unix", nil
	case unix.SOCK_DGRAM:
		return "unixgram", nil
	case unix.SOCK_SEQPACKET:
		return "unixpacket", nil
	default:
		return "", unix.ESOCKTNOSUPPORT
	}
}

func unixConnection(descriptor int) (network string, connected bool, err error) {
	network, err = unixSocketNetwork(descriptor)
	if err != nil {
		return "", false, err
	}
	if _, err := unix.Getpeername(descriptor); err != nil {
		if network == "unixgram" && err == unix.ENOTCONN {
			return network, false, nil
		}
		return "", false, fmt.Errorf("Getpeername(Unix): %w", err)
	}
	return network, true, nil
}

func (c *UnixConn) Close() {
	c.file.close()
}

// CloseWrite shuts down the writing half of the connection.
func (c *UnixConn) CloseWrite() error {
	if err := c.file.try(func(descriptor int) error { return unix.Shutdown(descriptor, unix.SHUT_WR) }); err != nil {
		return fmt.Errorf("Shutdown(SHUT_WR): %w", err)
	}
	return nil
}

// PeerCredentials returns the credentials recorded when the peer connected.
func (c *UnixConn) PeerCredentials() (unix.Ucred, error) {
	var credentials unix.Ucred
	err := c.file.try(func(descriptor int) error {
		cred, err := unix.GetsockoptUcred(descriptor, unix.SOL_SOCKET, unix.SO_PEERCRED)
		if err == nil {
			credentials = *cred
		}
		return err
	})
	if err != nil {
		return unix.Ucred{}, fmt.Errorf("GetsockoptUcred(SO_PEERCRED): %w", err)
	}
	return credentials, nil
}

// PeerPID returns a PID descriptor for the connected peer, owned by the caller.
func (c *UnixConn) PeerPID() (*PIDFD, error) {
	var pidFD int
	err := c.file.try(func(descriptor int) error {
		var err error
		pidFD, err = unix.GetsockoptInt(descriptor, unix.SOL_SOCKET, unix.SO_PEERPIDFD)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("GetsockoptInt(SO_PEERPIDFD): %w", err)
	}
	return &PIDFD{file: os.NewFile(uintptr(pidFD), "socket peer pidfd")}, nil
}

func (c *UnixConn) Read(ctx context.Context, data []byte) (int, error) {
	return c.file.read(ctx, data, c.network != "unixgram")
}

func (c *UnixConn) Write(ctx context.Context, data []byte) (int, error) {
	return c.file.write(ctx, data, c.network == "unix")
}

func (c *UnixConn) ReadFrom(ctx context.Context, data []byte) (int, utils.Option[net.UnixAddr], error) {
	var n int
	var from unix.Sockaddr
	err := c.file.operate(ctx, &c.file.readDirection, func(fd int) error {
		var err error
		n, from, err = unix.Recvfrom(fd, data, 0)
		n = max(n, 0)
		return err
	})
	if err != nil {
		err = fmt.Errorf("Recvfrom(): %w", err)
	} else if n == 0 && len(data) != 0 && c.network != "unixgram" {
		err = io.EOF
	}
	return n, unixAddress(from, c.network), err
}

// ReadMsg receives a message and up to maxFiles descriptors. The caller owns
// the returned files. A zero limit rejects messages that include descriptors.
func (c *UnixConn) ReadMsg(ctx context.Context, data []byte, maxFiles int) (n int, control UnixControl, flags int, from utils.Option[net.UnixAddr], err error) {
	if maxFiles < 0 || maxFiles > MaxMessageFiles {
		return 0, UnixControl{}, 0, from, fmt.Errorf("invalid Unix message file limit %d", maxFiles)
	}
	var ancillary []byte
	if maxFiles != 0 {
		ancillary = make([]byte, unix.CmsgSpace(4*maxFiles))
	}
	var oobn int
	var address syscall.Sockaddr
	err = c.file.operate(ctx, &c.file.readDirection, func(fd int) error {
		var err error
		// The standard decoder keeps its address buffer on the stack.
		n, oobn, flags, address, err = syscall.Recvmsg(fd, data, ancillary, unix.MSG_CMSG_CLOEXEC)
		n = max(n, 0)
		return err
	})
	if err != nil {
		return n, UnixControl{}, flags, from, fmt.Errorf("Recvmsg(): %w", err)
	}
	if addr, ok := address.(*syscall.SockaddrUnix); ok && addr.Name != "" {
		from = utils.Some(net.UnixAddr{Name: addr.Name, Net: c.network})
	}
	if oobn != 0 || flags&unix.MSG_CTRUNC != 0 {
		control, err = decodeUnixControl(ancillary[:oobn], maxFiles, flags)
	}
	if err == nil && n == 0 && len(control.Files) == 0 && len(data) != 0 && c.network != "unixgram" {
		err = io.EOF
	}
	return n, control, flags, from, err
}

func (c *UnixConn) WriteTo(ctx context.Context, data []byte, to net.UnixAddr) (int, error) {
	if c.connected {
		return 0, net.ErrWriteToConnected
	}
	return c.WriteMsg(ctx, data, UnixControl{}, utils.Some(to))
}

// WriteMsg sends a message and borrows the files in control. The caller must
// keep them open until WriteMsg returns.
func (c *UnixConn) WriteMsg(ctx context.Context, data []byte, control UnixControl, to utils.Option[net.UnixAddr]) (n int, err error) {
	if c.network == "unixgram" && c.connected {
		return 0, net.ErrWriteToConnected
	}
	var address unix.Sockaddr
	if to, ok := to.Get(); ok {
		if to.Net != c.network {
			return 0, unix.EAFNOSUPPORT
		}
		address = &unix.SockaddrUnix{Name: to.Name}
	}
	ancillary, err := control.encode()
	if err != nil {
		return 0, err
	}
	err = c.file.operate(ctx, &c.file.writeDirection, func(fd int) error {
		var err error
		n, err = unix.SendmsgN(fd, data, ancillary, address, 0)
		n = max(n, 0)
		return err
	})
	runtime.KeepAlive(control.Files)
	if err != nil {
		return n, fmt.Errorf("Sendmsg(): %w", err)
	}
	return n, nil
}

func unixAddress(address unix.Sockaddr, network string) utils.Option[net.UnixAddr] {
	if address, ok := address.(*unix.SockaddrUnix); ok && address.Name != "" {
		return utils.Some(net.UnixAddr{Name: address.Name, Net: network})
	}
	return utils.None[net.UnixAddr]()
}

// UnixListener owns a Unix socket and exposes cancellable accepts.
type UnixListener struct {
	file       *file
	addr       net.UnixAddr
	unlinkPath utils.Option[utils.AbsPath]
	unlink     sync.Once
}

// UnixListenerFromFD duplicates a nonblocking listener for network "unix" or
// "unixpacket". The caller retains ownership of the original descriptor and socket path.
func UnixListenerFromFD(network string, descriptor int) (*UnixListener, error) {
	duplicate, err := duplicateNonblocking(descriptor)
	if err != nil {
		return nil, err
	}
	addr, err := unixListenerAddr(network, duplicate)
	if err != nil {
		_ = unix.Close(duplicate)
		return nil, err
	}
	file, err := newFile(duplicate)
	if err != nil {
		return nil, err
	}
	return &UnixListener{file: file, addr: addr}, nil
}

func unixListenerAddr(network string, descriptor int) (net.UnixAddr, error) {
	actual, err := unixSocketNetwork(descriptor)
	if err != nil {
		return net.UnixAddr{}, err
	}
	if actual != network {
		return net.UnixAddr{}, fmt.Errorf("descriptor %d uses %s, expected %s: %w", descriptor, actual, network, unix.EPROTOTYPE)
	}
	listening, err := unix.GetsockoptInt(descriptor, unix.SOL_SOCKET, unix.SO_ACCEPTCONN)
	if err != nil {
		return net.UnixAddr{}, fmt.Errorf("GetsockoptInt(SO_ACCEPTCONN): %w", err)
	}
	if listening == 0 {
		return net.UnixAddr{}, fmt.Errorf("descriptor %d is not listening", descriptor)
	}
	addr, err := unix.Getsockname(descriptor)
	if err != nil {
		return net.UnixAddr{}, fmt.Errorf("Getsockname(Unix): %w", err)
	}
	local, ok := addr.(*unix.SockaddrUnix)
	if !ok {
		return net.UnixAddr{}, fmt.Errorf("unexpected Unix socket address %T", addr)
	}
	return net.UnixAddr{Name: local.Name, Net: network}, nil
}

// ListenUnix binds a Unix stream or sequenced-packet address.
// Close removes a filesystem socket created by ListenUnix.
func ListenUnix(network string, local net.UnixAddr) (*UnixListener, error) {
	var kind int
	switch network {
	case "unix":
		kind = unix.SOCK_STREAM
	case "unixpacket":
		kind = unix.SOCK_SEQPACKET
	default:
		return nil, net.UnknownNetworkError(network)
	}
	if local.Name == "" {
		return nil, &net.AddrError{Err: "missing address", Addr: local.Name}
	}
	local.Net = network
	unlinkPath := utils.None[utils.AbsPath]()
	if local.Name[0] != '@' && local.Name[0] != 0 {
		path := local.Name
		if !filepath.IsAbs(path) {
			dir, err := os.Getwd()
			if err != nil {
				return nil, fmt.Errorf("Getwd(): %w", err)
			}
			// Preserve the kernel's resolution of symlinks followed by "..".
			path = dir + "/" + path
		}
		unlinkPath = utils.Some(utils.AbsPath(path))
	}
	file, _, err := listenSocket(unix.AF_UNIX, kind, &unix.SockaddrUnix{Name: local.Name}, false, unlinkPath)
	if err != nil {
		return nil, fmt.Errorf("ListenUnix(%s): %w", local.Name, err)
	}
	return &UnixListener{file: file, addr: local, unlinkPath: unlinkPath}, nil
}

func (l *UnixListener) Addr() net.Addr {
	addr := l.addr
	return &addr
}

// File returns a nonblocking duplicate owned by the caller. The two
// descriptors share file status flags. Keep O_NONBLOCK set.
func (l *UnixListener) File() (*os.File, error) {
	return l.file.dupFile("Unix listener")
}

// OwnerUID returns the UID of the listener socket, including for abstract sockets.
func (l *UnixListener) OwnerUID() (uint32, error) {
	var stat unix.Stat_t
	err := l.file.try(func(descriptor int) error {
		return unix.Fstat(descriptor, &stat)
	})
	if err != nil {
		return 0, fmt.Errorf("Fstat(Unix listener): %w", err)
	}
	return stat.Uid, nil
}

func (l *UnixListener) Close() {
	l.unlink.Do(func() {
		if path, ok := l.unlinkPath.Get(); ok {
			_ = unix.Unlink(path.String())
		}
	})
	l.file.close()
}

func (l *UnixListener) Accept(ctx context.Context) (*UnixConn, error) {
	conn, err := l.file.accept(ctx)
	if err != nil {
		return nil, err
	}
	return &UnixConn{file: conn, network: l.addr.Net, connected: true}, nil
}
