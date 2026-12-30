package io

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"

	"github.com/pompon0/pompon0-qwen/utils"
	"golang.org/x/sys/unix"
)

// TCPConn owns a TCP socket and exposes cancellable byte I/O.
type TCPConn struct {
	file *file
}

// TCPConnFromFD duplicates a connected nonblocking TCP descriptor.
// The caller retains ownership of the original descriptor.
func TCPConnFromFD(descriptor int) (*TCPConn, error) {
	duplicate, err := duplicateNonblocking(descriptor)
	if err != nil {
		return nil, err
	}
	if err := checkTCPConnection(duplicate); err != nil {
		_ = unix.Close(duplicate)
		return nil, err
	}
	file, err := newFile(duplicate)
	if err != nil {
		return nil, err
	}
	return &TCPConn{file: file}, nil
}

func checkTCPConnection(descriptor int) error {
	protocol, err := unix.GetsockoptInt(descriptor, unix.SOL_SOCKET, unix.SO_PROTOCOL)
	if err != nil {
		return fmt.Errorf("GetsockoptInt(SO_PROTOCOL): %w", err)
	}
	if protocol != unix.IPPROTO_TCP {
		return fmt.Errorf("descriptor %d is not a TCP socket", descriptor)
	}
	kind, err := unix.GetsockoptInt(descriptor, unix.SOL_SOCKET, unix.SO_TYPE)
	if err != nil {
		return fmt.Errorf("GetsockoptInt(SO_TYPE): %w", err)
	}
	if kind != unix.SOCK_STREAM {
		return fmt.Errorf("descriptor %d is not a TCP stream socket", descriptor)
	}
	if _, err := unix.Getpeername(descriptor); err != nil {
		return fmt.Errorf("Getpeername(TCP): %w", err)
	}
	return nil
}

// DialTCP connects a fresh TCP socket using the caller's context.
func DialTCP(ctx context.Context, network string, local utils.Option[net.TCPAddr], remote net.TCPAddr) (*TCPConn, error) {
	family := unix.AF_INET
	switch network {
	case "tcp":
		if len(remote.IP) != 0 && remote.IP.To4() == nil || len(remote.IP) == 0 && localTCP6(local) {
			family = unix.AF_INET6
		}
	case "tcp4":
	case "tcp6":
		if remote.IP.To4() != nil {
			return nil, fmt.Errorf("remote address %s: %w", remote.String(), unix.EAFNOSUPPORT)
		}
		family = unix.AF_INET6
	default:
		return nil, net.UnknownNetworkError(network)
	}

	if len(remote.IP) == 0 || remote.IP.IsUnspecified() {
		if family == unix.AF_INET {
			remote.IP = net.IPv4(127, 0, 0, 1)
		} else {
			remote.IP = net.IPv6loopback
		}
	}
	destination, err := tcpSockaddr(family, remote)
	if err != nil {
		return nil, fmt.Errorf("remote address %s: %w", remote.String(), err)
	}
	source := utils.None[unix.Sockaddr]()
	if addr, ok := local.Get(); ok {
		address, err := tcpSockaddr(family, addr)
		if err != nil {
			return nil, fmt.Errorf("local address %s: %w", addr.String(), err)
		}
		source = utils.Some(address)
	}
	file, err := dialSocket(ctx, family, unix.SOCK_STREAM, source, destination)
	if err != nil {
		return nil, fmt.Errorf("DialTCP(%s): %w", remote.String(), err)
	}
	return &TCPConn{file: file}, nil
}

func localTCP6(local utils.Option[net.TCPAddr]) bool {
	addr, ok := local.Get()
	return ok && len(addr.IP) != 0 && addr.IP.To4() == nil
}

func tcpSockaddr(family int, addr net.TCPAddr) (unix.Sockaddr, error) {
	if addr.Port < 0 || addr.Port > 65535 {
		return nil, &net.AddrError{Err: "invalid port", Addr: addr.String()}
	}
	wildcard := len(addr.IP) == 0 || addr.IP.IsUnspecified()
	if family == unix.AF_INET {
		ip := addr.IP.To4()
		if !wildcard && ip == nil {
			return nil, unix.EAFNOSUPPORT
		}
		result := &unix.SockaddrInet4{Port: addr.Port}
		if !wildcard {
			copy(result.Addr[:], ip)
		}
		return result, nil
	}
	ip := addr.IP.To16()
	if !wildcard && (ip == nil || addr.IP.To4() != nil) {
		return nil, unix.EAFNOSUPPORT
	}
	result := &unix.SockaddrInet6{Port: addr.Port}
	if !wildcard {
		copy(result.Addr[:], ip)
	}
	if addr.Zone != "" {
		id, err := strconv.ParseUint(addr.Zone, 10, 32)
		if err != nil {
			iface, err := net.InterfaceByName(addr.Zone)
			if err != nil {
				return nil, fmt.Errorf("InterfaceByName(%s): %w", addr.Zone, err)
			}
			id = uint64(iface.Index)
		}
		result.ZoneId = uint32(id)
	}
	return result, nil
}

func (c *TCPConn) Close() {
	c.file.close()
}

func (c *TCPConn) Read(ctx context.Context, data []byte) (int, error) {
	return c.file.read(ctx, data, true)
}

func (c *TCPConn) Write(ctx context.Context, data []byte) (int, error) {
	return c.file.write(ctx, data, true)
}

// TCPListener owns a TCP socket and exposes cancellable accepts.
type TCPListener struct {
	file *file
	addr net.TCPAddr
}

// ListenTCP binds a local TCP address. A zero port asks the kernel to pick one.
func ListenTCP(network string, local net.TCPAddr) (*TCPListener, error) {
	wildcard := len(local.IP) == 0 || local.IP.IsUnspecified()
	family := unix.AF_INET
	switch network {
	case "tcp":
		if wildcard || local.IP.To4() == nil {
			family = unix.AF_INET6
		}
	case "tcp4":
	case "tcp6":
		if local.IP.To4() != nil {
			return nil, fmt.Errorf("local address %s: %w", local.String(), unix.EAFNOSUPPORT)
		}
		family = unix.AF_INET6
	default:
		return nil, net.UnknownNetworkError(network)
	}

	listener, err := listenTCP(family, network == "tcp6", local)
	if network == "tcp" && wildcard && (errors.Is(err, unix.EAFNOSUPPORT) || errors.Is(err, unix.EPROTONOSUPPORT) || errors.Is(err, unix.EADDRNOTAVAIL)) {
		listener, err = listenTCP(unix.AF_INET, false, local)
	}
	if err != nil {
		return nil, fmt.Errorf("ListenTCP(%s): %w", local.String(), err)
	}
	return listener, nil
}

func listenTCP(family int, ipv6Only bool, local net.TCPAddr) (*TCPListener, error) {
	address, err := tcpSockaddr(family, local)
	if err != nil {
		return nil, err
	}
	file, bound, err := listenSocket(family, unix.SOCK_STREAM, address, ipv6Only, utils.None[utils.AbsPath]())
	if err != nil {
		return nil, err
	}

	var addr net.TCPAddr
	switch bound := bound.(type) {
	case *unix.SockaddrInet4:
		addr = net.TCPAddr{IP: bound.Addr[:], Port: bound.Port}
	case *unix.SockaddrInet6:
		addr = net.TCPAddr{IP: bound.Addr[:], Port: bound.Port, Zone: local.Zone}
	default:
		file.close()
		return nil, fmt.Errorf("unexpected TCP socket address %T", bound)
	}
	return &TCPListener{file: file, addr: addr}, nil
}

func (l *TCPListener) Close() {
	l.file.close()
}

func (l *TCPListener) Addr() net.Addr { return &l.addr }

func (l *TCPListener) Accept(ctx context.Context) (*TCPConn, error) {
	conn, err := l.file.accept(ctx)
	if err != nil {
		return nil, err
	}
	return &TCPConn{file: conn}, nil
}
