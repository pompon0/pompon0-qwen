package io

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"

	"github.com/pompon0/pompon0-qwen/io/internal/fd"
	"github.com/pompon0/pompon0-qwen/utils"
	"golang.org/x/sys/unix"
)

// UnixConn owns a Unix socket and exposes cancellable byte and message I/O.
type UnixConn struct {
	file      fd.File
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
	return &UnixConn{file: fd.File{File: file}, network: network, connected: true}, nil
}

// WrapUnixConn copies an existing standard Unix socket to an independently
// owned file. The caller retains ownership of conn.
func WrapUnixConn(conn *net.UnixConn) (*UnixConn, error) {
	file, err := conn.File()
	if err != nil {
		return nil, fmt.Errorf("File(unix socket): %w", err)
	}
	return &UnixConn{file: fd.File{File: file}, network: conn.LocalAddr().Network(), connected: conn.RemoteAddr() != nil}, nil
}

func (c *UnixConn) Close() error {
	return c.file.Close()
}

func (c *UnixConn) Read(ctx context.Context, data []byte) (int, error) {
	return c.file.Read(ctx, data, c.network != "unixgram")
}

func (c *UnixConn) Write(ctx context.Context, data []byte) (int, error) {
	return c.file.Write(ctx, data, c.network == "unix")
}

func (c *UnixConn) ReadFrom(ctx context.Context, data []byte) (int, utils.Option[net.UnixAddr], error) {
	var n int
	var from unix.Sockaddr
	err := c.file.Operate(ctx, fd.ReadReady, func(fd int) error {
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

func (c *UnixConn) ReadMsg(ctx context.Context, data, control []byte) (n, oobn, flags int, from utils.Option[net.UnixAddr], err error) {
	var address syscall.Sockaddr
	err = c.file.Operate(ctx, fd.ReadReady, func(fd int) error {
		var err error
		// The standard decoder keeps its address buffer on the stack.
		n, oobn, flags, address, err = syscall.Recvmsg(fd, data, control, unix.MSG_CMSG_CLOEXEC)
		n = max(n, 0)
		return err
	})
	if err != nil {
		err = fmt.Errorf("Recvmsg(): %w", err)
	} else if n == 0 && len(data) != 0 && c.network != "unixgram" {
		err = io.EOF
	}
	if addr, ok := address.(*syscall.SockaddrUnix); ok && addr.Name != "" {
		from = utils.Some(net.UnixAddr{Name: addr.Name, Net: c.network})
	}
	return n, oobn, flags, from, err
}

func (c *UnixConn) WriteTo(ctx context.Context, data []byte, to net.UnixAddr) (int, error) {
	if c.connected {
		return 0, net.ErrWriteToConnected
	}
	n, _, err := c.WriteMsg(ctx, data, nil, utils.Some(to))
	return n, err
}

func (c *UnixConn) WriteMsg(ctx context.Context, data, control []byte, to utils.Option[net.UnixAddr]) (n, oobn int, err error) {
	if c.network == "unixgram" && c.connected {
		return 0, 0, net.ErrWriteToConnected
	}
	var address unix.Sockaddr
	if to, ok := to.Get(); ok {
		if to.Net != c.network {
			return 0, 0, unix.EAFNOSUPPORT
		}
		address = &unix.SockaddrUnix{Name: to.Name}
	}
	err = c.file.Operate(ctx, fd.WriteReady, func(fd int) error {
		var err error
		n, err = unix.SendmsgN(fd, data, control, address, 0)
		n = max(n, 0)
		return err
	})
	if err != nil {
		return n, 0, fmt.Errorf("Sendmsg(): %w", err)
	}
	return n, len(control), nil
}

func unixAddress(address unix.Sockaddr, network string) utils.Option[net.UnixAddr] {
	if address, ok := address.(*unix.SockaddrUnix); ok && address.Name != "" {
		return utils.Some(net.UnixAddr{Name: address.Name, Net: network})
	}
	return utils.None[net.UnixAddr]()
}

// UnixListener owns a Unix socket and exposes cancellable accepts.
type UnixListener struct {
	file       fd.File
	addr       net.UnixAddr
	unlinkPath string
	unlink     sync.Once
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
	var unlinkPath string
	if local.Name[0] != '@' && local.Name[0] != 0 {
		unlinkPath = local.Name
		if !filepath.IsAbs(unlinkPath) {
			dir, err := os.Getwd()
			if err != nil {
				return nil, fmt.Errorf("Getwd(): %w", err)
			}
			// Preserve the kernel's resolution of symlinks followed by "..".
			unlinkPath = dir + "/" + unlinkPath
		}
	}
	file, _, err := listenSocket(unix.AF_UNIX, kind, &unix.SockaddrUnix{Name: local.Name}, false, unlinkPath)
	if err != nil {
		return nil, fmt.Errorf("ListenUnix(%s): %w", local.Name, err)
	}
	return &UnixListener{file: fd.File{File: file}, addr: local, unlinkPath: unlinkPath}, nil
}

func (l *UnixListener) Addr() net.Addr {
	addr := l.addr
	return &addr
}

func (l *UnixListener) Close() error {
	var unlinkErr error
	l.unlink.Do(func() {
		if l.unlinkPath == "" {
			return
		}
		if err := unix.Unlink(l.unlinkPath); err != nil && !errors.Is(err, unix.ENOENT) {
			unlinkErr = fmt.Errorf("Unlink(%s): %w", l.unlinkPath, err)
		}
	})
	return errors.Join(unlinkErr, l.file.Close())
}

func (l *UnixListener) Accept(ctx context.Context) (*UnixConn, error) {
	conn, err := l.file.Accept(ctx)
	if err != nil {
		return nil, err
	}
	return &UnixConn{file: conn, network: l.addr.Net, connected: true}, nil
}
