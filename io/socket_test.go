package io

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pompon0/pompon0-qwen/utils"
	"golang.org/x/sys/unix"
)

func unixPair(t *testing.T) (*UnixConn, *os.File) {
	t.Helper()
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(pair[0])
	peer := os.NewFile(uintptr(pair[1]), "test peer")
	t.Cleanup(func() { _ = peer.Close() })
	if err := unix.SetsockoptInt(pair[0], unix.SOL_SOCKET, unix.SO_SNDBUF, 4096); err != nil {
		t.Fatal(err)
	}
	conn, err := UnixConnFromFD(pair[0])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)
	return conn, peer
}

func TestTCPListenerCancellationKeepsOriginalOpen(t *testing.T) {
	listener, err := ListenTCP("tcp4", net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if conn, err := listener.Accept(ctx); !errors.Is(err, context.DeadlineExceeded) {
		if conn != nil {
			conn.Close()
		}
		t.Fatalf("Accept without a peer returned %v", err)
	}

	ctx, cancel = context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	remote := *listener.Addr().(*net.TCPAddr)
	peer, err := DialTCP(ctx, "tcp4", utils.None[net.TCPAddr](), remote)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	conn, err := listener.Accept(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write(ctx, []byte{42}); err != nil {
		t.Fatal(err)
	}
	var data [1]byte
	if _, err := peer.Read(ctx, data[:]); err != nil || data[0] != 42 {
		t.Fatalf("read from accepted connection: %v, %v", data, err)
	}

	readCtx, stopReading := context.WithTimeout(ctx, 20*time.Millisecond)
	defer stopReading()
	if n, err := conn.Read(readCtx, data[:]); n != 0 || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("blocked Read returned %d, %v", n, err)
	}
	if _, err := peer.Write(ctx, []byte{7}); err != nil {
		t.Fatal(err)
	}
	if n, err := conn.Read(ctx, data[:]); n != 1 || err != nil || data[0] != 7 {
		t.Fatalf("Read after cancellation returned %d, %v, data %v", n, err, data)
	}
}

func TestUnixWriteCancellationPreservesPartialCount(t *testing.T) {
	conn, peer := unixPair(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	writeCtx, stopWriting := context.WithTimeout(ctx, 20*time.Millisecond)
	defer stopWriting()
	data := make([]byte, 1<<20)
	n, err := conn.Write(writeCtx, data)
	if n <= 0 || n >= len(data) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("blocked Write returned %d, %v", n, err)
	}
	if err := peer.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(peer, data[:n]); err != nil {
		t.Fatal(err)
	}
	if n, err := conn.Write(ctx, []byte{9}); n != 1 || err != nil {
		t.Fatalf("Write after cancellation returned %d, %v", n, err)
	}
}

func TestUnixMsgTransfersCloseOnExecFiles(t *testing.T) {
	addr := net.UnixAddr{Name: filepath.Join(t.TempDir(), "rpc.sock"), Net: "unix"}
	listener, err := ListenUnix("unix", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	conn, err := DialUnix(ctx, "unix", utils.None[net.UnixAddr](), addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	peer, err := listener.Accept(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	file, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	n, err := conn.WriteMsg(ctx, []byte{1}, UnixControl{Files: []*os.File{file}}, utils.None[net.UnixAddr]())
	if n != 1 || err != nil {
		t.Fatalf("WriteMsg returned %d, %v", n, err)
	}
	var data [1]byte
	n, control, _, _, err := peer.ReadMsg(ctx, data[:], 1)
	for _, file := range control.Files {
		defer file.Close()
	}
	if err != nil || n != 1 || data[0] != 1 {
		t.Fatalf("ReadMsg returned %d, %v, data %v", n, err, data)
	}
	if len(control.Files) != 1 {
		t.Fatalf("received %d files, want one", len(control.Files))
	}
	flags, err := unix.FcntlInt(control.Files[0].Fd(), unix.F_GETFD, 0)
	if err != nil || flags&unix.FD_CLOEXEC == 0 {
		t.Fatalf("received FD flags: %d, %v", flags, err)
	}
}

func TestUnixMsgClosesFilesOverReceiveLimit(t *testing.T) {
	conn, peerFile := unixPair(t)
	peer, err := UnixConnFromFD(int(peerFile.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()

	reader, writer, err := NewPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	output, err := writer.File()
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	writer.Close()

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, err := conn.WriteMsg(ctx, []byte{1}, UnixControl{Files: []*os.File{output, output}}, utils.None[net.UnixAddr]()); err != nil {
		t.Fatal(err)
	}
	if err := output.Close(); err != nil {
		t.Fatal(err)
	}
	var data [1]byte
	_, control, _, _, err := peer.ReadMsg(ctx, data[:], 1)
	for _, file := range control.Files {
		defer file.Close()
	}
	if !errors.Is(err, unix.EMSGSIZE) || len(control.Files) != 0 {
		t.Fatalf("ReadMsg returned %d files and %v, want EMSGSIZE with no files", len(control.Files), err)
	}
	if _, err := reader.Read(ctx, data[:]); !errors.Is(err, io.EOF) {
		t.Fatalf("pipe still has a writer after rejecting the message: %v", err)
	}
}

func TestUnixListenerAcceptsSocket(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rpc.sock")
	listener, err := ListenUnix("unix", net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	peer, err := DialUnix(ctx, "unix", utils.None[net.UnixAddr](), net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	conn, err := listener.Accept(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	peer.Close()
	var data [1]byte
	if n, err := conn.Read(ctx, data[:]); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("Read after peer close returned %d, %v", n, err)
	}
	if n, err := conn.Write(ctx, data[:]); n != 0 || !errors.Is(err, unix.EPIPE) {
		t.Fatalf("Write after peer close returned %d, %v", n, err)
	}
}

func TestUnixDatagramAddresses(t *testing.T) {
	dir := t.TempDir()
	sender := net.UnixAddr{Name: filepath.Join(dir, "sender"), Net: "unixgram"}
	receiver := net.UnixAddr{Name: filepath.Join(dir, "receiver"), Net: "unixgram"}
	src := boundUnixDatagram(t, sender)
	dst := boundUnixDatagram(t, receiver)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if n, err := src.WriteTo(ctx, []byte{12}, receiver); n != 1 || err != nil {
		t.Fatalf("WriteTo returned %d, %v", n, err)
	}
	var data [1]byte
	n, from, err := dst.ReadFrom(ctx, data[:])
	address, ok := from.Get()
	if err != nil || n != 1 || data[0] != 12 || !ok || address != sender {
		t.Fatalf("ReadFrom returned %d, %v, %v, data %v", n, address, err, data)
	}
}

func boundUnixDatagram(t *testing.T, address net.UnixAddr) *UnixConn {
	t.Helper()
	descriptor, err := unix.Socket(unix.AF_UNIX, unix.SOCK_DGRAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(descriptor)
	if err := unix.Bind(descriptor, &unix.SockaddrUnix{Name: address.Name}); err != nil {
		t.Fatal(err)
	}
	conn, err := UnixConnFromFD(descriptor)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)
	return conn
}

func TestDialUnixFailsWhenListenerQueueIsFull(t *testing.T) {
	addr := net.UnixAddr{Name: filepath.Join(t.TempDir(), "rpc.sock"), Net: "unix"}
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	if err := unix.Bind(fd, &unix.SockaddrUnix{Name: addr.Name}); err != nil {
		t.Fatal(err)
	}
	if err := unix.Listen(fd, 0); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	queued, err := DialUnix(ctx, "unix", utils.None[net.UnixAddr](), addr)
	if err != nil {
		t.Fatal(err)
	}
	defer queued.Close()
	conn, err := DialUnix(ctx, "unix", utils.None[net.UnixAddr](), addr)
	if conn != nil {
		conn.Close()
	}
	if !errors.Is(err, unix.EAGAIN) {
		t.Fatalf("DialUnix with a full queue returned %v, want EAGAIN", err)
	}
}

func TestDialTCPBindsLocalAddress(t *testing.T) {
	for _, network := range []string{"tcp4", "tcp6"} {
		t.Run(network, func(t *testing.T) {
			ip := net.IPv4(127, 0, 0, 1)
			if network == "tcp6" {
				ip = net.IPv6loopback
			}
			listener, err := ListenTCP(network, net.TCPAddr{IP: ip})
			if network == "tcp6" && errors.Is(err, unix.EAFNOSUPPORT) {
				t.Skip("IPv6 unavailable")
			}
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			conn, err := DialTCP(ctx, network, utils.Some(net.TCPAddr{IP: ip}), *listener.Addr().(*net.TCPAddr))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			peer, err := listener.Accept(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()
			var peerAddr unix.Sockaddr
			if err := peer.file.operate(ctx, &peer.file.readDirection, func(descriptor int) error {
				var err error
				peerAddr, err = unix.Getpeername(descriptor)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			var sourcePort int
			switch addr := peerAddr.(type) {
			case *unix.SockaddrInet4:
				sourcePort = addr.Port
			case *unix.SockaddrInet6:
				sourcePort = addr.Port
			default:
				t.Fatalf("unknown TCP peer address %T", addr)
			}
			second, err := DialTCP(ctx, network, utils.Some(net.TCPAddr{IP: ip, Port: sourcePort}), *listener.Addr().(*net.TCPAddr))
			if second != nil {
				second.Close()
			}
			if !errors.Is(err, unix.EADDRINUSE) {
				t.Fatalf("DialTCP with source port in use returned %v", err)
			}
			if _, err := conn.Write(ctx, []byte{42}); err != nil {
				t.Fatal(err)
			}
			var data [1]byte
			if n, err := peer.Read(ctx, data[:]); err != nil || n != 1 || data[0] != 42 {
				t.Fatalf("read returned %d, %v, data %v", n, err, data)
			}
		})
	}
}

func TestDialTCPReportsConnectionRefused(t *testing.T) {
	// Bind a port without listening, so nothing else can claim it during the test.
	probe, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(probe)
	ip := [4]byte{127, 0, 0, 1}
	if err := unix.Bind(probe, &unix.SockaddrInet4{Addr: ip}); err != nil {
		t.Fatal(err)
	}
	addr, err := unix.Getsockname(probe)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	remote := net.TCPAddr{IP: ip[:], Port: addr.(*unix.SockaddrInet4).Port}
	conn, err := DialTCP(ctx, "tcp4", utils.None[net.TCPAddr](), remote)
	if conn != nil {
		conn.Close()
	}
	if !errors.Is(err, unix.ECONNREFUSED) {
		t.Fatalf("DialTCP returned %v, want ECONNREFUSED", err)
	}
}

func TestDialTCPCancelsWhileBacklogFull(t *testing.T) {
	listener, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(listener)
	ip := [4]byte{127, 0, 0, 1}
	if err := unix.Bind(listener, &unix.SockaddrInet4{Addr: ip}); err != nil {
		t.Fatal(err)
	}
	if err := unix.Listen(listener, 0); err != nil {
		t.Fatal(err)
	}
	addr, err := unix.Getsockname(listener)
	if err != nil {
		t.Fatal(err)
	}
	remote := net.TCPAddr{IP: ip[:], Port: addr.(*unix.SockaddrInet4).Port}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	first, err := DialTCP(ctx, "tcp4", utils.None[net.TCPAddr](), remote)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()

	waitCtx, stopWaiting := context.WithTimeout(ctx, 20*time.Millisecond)
	defer stopWaiting()
	second, err := DialTCP(waitCtx, "tcp4", utils.None[net.TCPAddr](), remote)
	if second != nil {
		second.Close()
		t.Skip("kernel accepted a second connection into the backlog")
	}
	if errors.Is(err, unix.ECONNREFUSED) || errors.Is(err, unix.ECONNRESET) {
		t.Skip("kernel rejects connections to a full TCP backlog")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("DialTCP with a full backlog returned %v, want DeadlineExceeded", err)
	}
}

func TestUnixListenerFromFD(t *testing.T) {
	for network, kind := range map[string]int{"unix": unix.SOCK_STREAM, "unixpacket": unix.SOCK_SEQPACKET} {
		t.Run(network, func(t *testing.T) {
			descriptor, err := unix.Socket(unix.AF_UNIX, kind|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer unix.Close(descriptor)
			path := filepath.Join(t.TempDir(), "rpc.sock")
			if err := unix.Bind(descriptor, &unix.SockaddrUnix{Name: path}); err != nil {
				t.Fatal(err)
			}
			if listener, err := UnixListenerFromFD(network, descriptor); err == nil {
				listener.Close()
				t.Fatal("UnixListenerFromFD accepted a socket before listen")
			}
			if err := unix.Listen(descriptor, 1); err != nil {
				t.Fatal(err)
			}
			otherNetwork := "unix"
			if network == otherNetwork {
				otherNetwork = "unixpacket"
			}
			if listener, err := UnixListenerFromFD(otherNetwork, descriptor); !errors.Is(err, unix.EPROTOTYPE) {
				if listener != nil {
					listener.Close()
				}
				t.Fatalf("UnixListenerFromFD for %s returned %v, want EPROTOTYPE", otherNetwork, err)
			}
			first, err := UnixListenerFromFD(network, descriptor)
			if err != nil {
				t.Fatal(err)
			}
			first.Close()

			listener, err := UnixListenerFromFD(network, descriptor)
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			if addr := listener.Addr(); addr.Network() != network || addr.String() != path {
				t.Fatalf("Addr returned %s %s, want %s %s", addr.Network(), addr, network, path)
			}
			peer, err := net.DialTimeout(network, path, time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			conn, err := listener.Accept(ctx)
			if err != nil {
				t.Fatal(err)
			}
			conn.Close()
		})
	}
}

func TestUnixListenerOwnsFilesystemPath(t *testing.T) {
	addr := net.UnixAddr{Name: filepath.Join(t.TempDir(), "rpc.sock"), Net: "unix"}
	listener, err := ListenUnix("unix", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	other, err := ListenUnix("unix", addr)
	if other != nil {
		other.Close()
	}
	if !errors.Is(err, unix.EADDRINUSE) {
		t.Fatalf("second ListenUnix returned %v, want EADDRINUSE", err)
	}
	if info, err := os.Lstat(addr.Name); err != nil || info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("original socket path missing after failed bind: %v, %v", info, err)
	}
	listener.Close()
	if _, err := os.Lstat(addr.Name); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket path after close: %v, want not exist", err)
	}
}
