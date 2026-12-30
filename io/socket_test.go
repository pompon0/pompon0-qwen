package io

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/pompon0/pompon0-qwen/utils"
	"golang.org/x/sys/unix"
)

func unixPair(t *testing.T) (*net.UnixConn, *net.UnixConn) {
	t.Helper()
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	first := os.NewFile(uintptr(pair[0]), "test socket")
	second := os.NewFile(uintptr(pair[1]), "test peer")
	defer first.Close()
	defer second.Close()
	conn, err := net.FileConn(first)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	peer, err := net.FileConn(second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { peer.Close() })
	return conn.(*net.UnixConn), peer.(*net.UnixConn)
}

func TestTCPListenerCancellationKeepsOriginalOpen(t *testing.T) {
	listener, err := ListenTCP("tcp4", net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if conn, err := listener.AcceptTCP(ctx); !errors.Is(err, context.DeadlineExceeded) {
		if conn != nil {
			conn.Close()
		}
		t.Fatalf("AcceptTCP without a peer returned %v", err)
	}

	ctx, cancel = context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	remote := *listener.Addr().(*net.TCPAddr)
	peer, err := DialTCP(ctx, "tcp4", utils.None[net.TCPAddr](), remote)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	conn, err := listener.AcceptTCP(ctx)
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
	standard, peer := unixPair(t)
	conn, err := WrapUnixConn(standard)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := standard.SetWriteBuffer(4096); err != nil {
		t.Fatal(err)
	}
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
	peer, err := listener.AcceptUnix(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	file, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	rights := unix.UnixRights(int(file.Fd()))
	n, oobn, err := conn.WriteMsgUnix(ctx, []byte{1}, rights, utils.None[net.UnixAddr]())
	runtime.KeepAlive(file)
	if n != 1 || oobn != len(rights) || err != nil {
		t.Fatalf("WriteMsgUnix returned %d, %d, %v", n, oobn, err)
	}
	var data [1]byte
	control := make([]byte, unix.CmsgSpace(4))
	n, oobn, _, _, err = peer.ReadMsgUnix(ctx, data[:], control)
	if err != nil || n != 1 || data[0] != 1 {
		t.Fatalf("ReadMsgUnix returned %d, %v, data %v", n, err, data)
	}
	messages, err := unix.ParseSocketControlMessage(control[:oobn])
	if err != nil || len(messages) != 1 {
		t.Fatalf("control messages: %v, %v", messages, err)
	}
	fds, err := unix.ParseUnixRights(&messages[0])
	if err != nil || len(fds) != 1 {
		t.Fatalf("received descriptors: %v, %v", fds, err)
	}
	defer unix.Close(fds[0])
	flags, err := unix.FcntlInt(uintptr(fds[0]), unix.F_GETFD, 0)
	if err != nil || flags&unix.FD_CLOEXEC == 0 {
		t.Fatalf("received FD flags: %d, %v", flags, err)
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
	conn, err := listener.AcceptUnix(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := peer.Close(); err != nil {
		t.Fatal(err)
	}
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
	source, err := net.ListenUnixgram("unixgram", &sender)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	destination, err := net.ListenUnixgram("unixgram", &receiver)
	if err != nil {
		t.Fatal(err)
	}
	defer destination.Close()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	src, err := WrapUnixConn(source)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	dst, err := WrapUnixConn(destination)
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if n, err := src.WriteToUnix(ctx, []byte{12}, receiver); n != 1 || err != nil {
		t.Fatalf("WriteToUnix returned %d, %v", n, err)
	}
	var data [1]byte
	n, from, err := dst.ReadFromUnix(ctx, data[:])
	address, ok := from.Get()
	if err != nil || n != 1 || data[0] != 12 || !ok || address != sender {
		t.Fatalf("ReadFromUnix returned %d, %v, %v, data %v", n, address, err, data)
	}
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
			peer, err := listener.AcceptTCP(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()
			raw, err := peer.SyscallConn()
			if err != nil {
				t.Fatal(err)
			}
			var peerAddr unix.Sockaddr
			var addressErr error
			if err := raw.Control(func(fd uintptr) {
				peerAddr, addressErr = unix.Getpeername(int(fd))
			}); err != nil {
				t.Fatal(err)
			}
			if addressErr != nil {
				t.Fatal(addressErr)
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
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(addr.Name); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket path after close: %v, want not exist", err)
	}
}
