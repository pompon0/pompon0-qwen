package io

import (
	"context"
	"fmt"

	"github.com/pompon0/pompon0-qwen/utils"
	"golang.org/x/sys/unix"
)

func dialSocket(ctx context.Context, family, kind int, local utils.Option[unix.Sockaddr], remote unix.Sockaddr) (file *file, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	descriptor, err := unix.Socket(family, kind|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("Socket(): %w", err)
	}
	socket, err := newFile(descriptor)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			socket.close()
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

func waitForConnect(ctx context.Context, file *file) error {
	return file.operate(ctx, &file.writeDirection, func(descriptor int) error {
		status, err := unix.GetsockoptInt(descriptor, unix.SOL_SOCKET, unix.SO_ERROR)
		if err != nil {
			return fmt.Errorf("GetsockoptInt(SO_ERROR): %w", err)
		}
		switch errno := unix.Errno(status); errno {
		case 0: // OK
		case unix.EINPROGRESS, unix.EALREADY, unix.EINTR:
			return unix.EAGAIN
		case unix.EISCONN:
			return nil
		default:
			return fmt.Errorf("Connect(): %w", errno)
		}
		// Writability can be reported spuriously. Verify the peer exists.
		switch _, err := unix.Getpeername(descriptor); err {
		case nil: // OK
		case unix.ENOTCONN:
			return unix.EAGAIN
		case unix.EINTR:
			return err
		default:
			return fmt.Errorf("Getpeername(): %w", err)
		}
		return nil
	})
}
