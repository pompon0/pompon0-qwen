package io

import (
	"context"
	"fmt"
	"os"

	"github.com/pompon0/pompon0-qwen/utils"
	"golang.org/x/sys/unix"
)

func dialSocket(ctx context.Context, family, kind int, local utils.Option[unix.Sockaddr], remote unix.Sockaddr) (file *os.File, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	descriptor, err := unix.Socket(family, kind|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("Socket(): %w", err)
	}
	socket := os.NewFile(uintptr(descriptor), "dial socket")
	defer func() {
		if err != nil {
			_ = socket.Close()
		}
	}()
	if addr, ok := local.Get(); ok {
		if err := unix.Bind(descriptor, addr); err != nil {
			return nil, fmt.Errorf("Bind(): %w", err)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	switch err := unix.Connect(descriptor, remote); err {
	case nil, unix.EISCONN:
	case unix.EINPROGRESS, unix.EALREADY, unix.EINTR:
		if err := waitForConnect(ctx, socket); err != nil {
			return nil, err
		}
	default:
		// In particular, Unix backlog exhaustion returns EAGAIN immediately.
		return nil, fmt.Errorf("Connect(): %w", err)
	}
	if family != unix.AF_UNIX {
		// Match the standard dialer's TCP defaults. These options are best effort.
		_ = unix.SetsockoptInt(descriptor, unix.IPPROTO_TCP, unix.TCP_NODELAY, 1)
		_ = unix.SetsockoptInt(descriptor, unix.SOL_SOCKET, unix.SO_KEEPALIVE, 1)
		_ = unix.SetsockoptInt(descriptor, unix.IPPROTO_TCP, unix.TCP_KEEPIDLE, 15)
		_ = unix.SetsockoptInt(descriptor, unix.IPPROTO_TCP, unix.TCP_KEEPINTVL, 15)
		_ = unix.SetsockoptInt(descriptor, unix.IPPROTO_TCP, unix.TCP_KEEPCNT, 9)
	}
	return socket, nil
}

func waitForConnect(ctx context.Context, file *os.File) error {
	raw, err := file.SyscallConn()
	if err != nil {
		return fmt.Errorf("SyscallConn(): %w", err)
	}
	// Dialing still owns the file exclusively, so cancellation can close it
	// directly. Wait for the cancellation callback if it has already started.
	closed := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(closed)
		_ = file.Close()
	})
	var connectErr error
	waitErr := raw.Write(func(descriptor uintptr) bool {
		// Check before waiting as well. The connection may already have
		// completed by the time the poller prepares this operation.
		fd := int(descriptor)
		status, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ERROR)
		if err != nil {
			connectErr = fmt.Errorf("GetsockoptInt(SO_ERROR): %w", err)
			return true
		}
		switch errno := unix.Errno(status); errno {
		case 0:
			// Writability can be reported spuriously. Verify the peer exists.
			_, err := unix.Getpeername(fd)
			switch err {
			case nil:
				return true
			case unix.ENOTCONN, unix.EINTR:
				return false
			default:
				connectErr = fmt.Errorf("Getpeername(): %w", err)
				return true
			}
		case unix.EINPROGRESS, unix.EALREADY, unix.EINTR:
			return false
		case unix.EISCONN:
			return true
		default:
			connectErr = fmt.Errorf("Connect(): %w", errno)
			return true
		}
	})
	if !stop() {
		<-closed
		return ctx.Err()
	}
	if waitErr != nil {
		return fmt.Errorf("Write(connect readiness): %w", waitErr)
	}
	return connectErr
}
