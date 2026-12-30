package io

import (
	"fmt"

	"github.com/pompon0/pompon0-qwen/utils"
	"golang.org/x/sys/unix"
)

func listenSocket(family, kind int, address unix.Sockaddr, ipv6Only bool, unlinkPath utils.Option[utils.AbsPath]) (file *file, bound unix.Sockaddr, err error) {
	descriptor, err := unix.Socket(family, kind|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("Socket(): %w", err)
	}
	socket, err := newFile(descriptor)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if err != nil {
			socket.close()
		}
	}()
	if family == unix.AF_INET6 {
		v6Only := 0
		if ipv6Only {
			v6Only = 1
		}
		if err := unix.SetsockoptInt(descriptor, unix.IPPROTO_IPV6, unix.IPV6_V6ONLY, v6Only); err != nil {
			return nil, nil, fmt.Errorf("SetsockoptInt(IPV6_V6ONLY): %w", err)
		}
	}
	if family != unix.AF_UNIX {
		if err := unix.SetsockoptInt(descriptor, unix.SOL_SOCKET, unix.SO_REUSEADDR, 1); err != nil {
			return nil, nil, fmt.Errorf("SetsockoptInt(SO_REUSEADDR): %w", err)
		}
	}
	if err := unix.Bind(descriptor, address); err != nil {
		return nil, nil, fmt.Errorf("Bind(): %w", err)
	}
	if path, ok := unlinkPath.Get(); ok {
		defer func() {
			if err != nil {
				_ = unix.Unlink(path.String())
			}
		}()
	}
	if err := unix.Listen(descriptor, unix.SOMAXCONN); err != nil {
		return nil, nil, fmt.Errorf("Listen(): %w", err)
	}
	bound, err = unix.Getsockname(descriptor)
	if err != nil {
		return nil, nil, fmt.Errorf("Getsockname(): %w", err)
	}
	return socket, bound, nil
}
