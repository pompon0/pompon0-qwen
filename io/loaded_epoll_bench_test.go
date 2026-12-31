package io

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/scope"
	"golang.org/x/sys/unix"
)

const loadedDescriptors = 500
const loadedBatch = 32

type loadedEndpoint struct {
	peer     *os.File
	read     func([]byte) (int, error)
	write    func([]byte) (int, error)
	waitRead func([]byte, func() error) (int, error)
}

type loadedSocket struct {
	name    string
	network string
	kind    int
}

var tcpBenchmarkAddress = net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)}

// BenchmarkLoadedEpoll rotates I/O across 500 registered descriptors. Peer
// descriptors stay blocking and outside epoll. Every cancellable endpoint
// uses the local poller, and every standard endpoint uses Go's poller.
func BenchmarkLoadedEpoll(b *testing.B) {
	kinds := []loadedSocket{
		{name: "pipe"},
		{name: "tcp", network: "tcp4", kind: unix.SOCK_STREAM},
		{name: "unix-stream", network: "unix", kind: unix.SOCK_STREAM},
		{name: "unix-datagram", network: "unixgram", kind: unix.SOCK_DGRAM},
		{name: "unix-seqpacket", network: "unixpacket", kind: unix.SOCK_SEQPACKET},
	}
	for _, kind := range kinds {
		b.Run(kind.name, func(b *testing.B) {
			for _, implementation := range []string{"standard", "cancellable"} {
				cancellable := implementation == "cancellable"
				for _, operation := range []string{"Read", "Write", "WaitRead"} {
					b.Run(operation+"/"+implementation, func(b *testing.B) {
						endpoints := openLoadedEndpoints(b, kind, cancellable, operation == "Write")
						if operation == "WaitRead" {
							benchmarkLoadedWaitRead(b, endpoints)
						} else {
							benchmarkLoadedReady(b, endpoints, operation == "Write")
						}
					})
				}
				if kind.kind != 0 && kind.kind != unix.SOCK_DGRAM {
					b.Run("Accept/"+implementation, func(b *testing.B) {
						benchmarkLoadedAccept(b, kind, cancellable)
					})
				}
			}
		})
	}
}

func openLoadedEndpoints(b *testing.B, kind loadedSocket, cancellable, write bool) []loadedEndpoint {
	b.Helper()
	endpoints := make([]loadedEndpoint, loadedDescriptors)
	switch kind.name {
	case "pipe":
		for i := range endpoints {
			endpoints[i] = openLoadedPipe(b, cancellable, write)
		}
	case "tcp":
		// The setup listener is closed before timing so only the accepted
		// sockets occupy the poller under test.
		listener := openLoadedListener(b, kind, cancellable, "")
		defer listener.close()
		for i := range endpoints {
			peer := connectLoadedPeer(b, kind, listener.addr)
			b.Cleanup(func() { _ = peer.Close() })
			endpoints[i] = listener.endpoint(peer)
		}
	default:
		for i := range endpoints {
			pair, err := unix.Socketpair(unix.AF_UNIX, kind.kind|unix.SOCK_CLOEXEC, 0)
			if err != nil {
				b.Fatal(err)
			}
			peer := os.NewFile(uintptr(pair[1]), "benchmark peer")
			b.Cleanup(func() { _ = peer.Close() })
			if cancellable {
				file, err := newFile(pair[0])
				if err != nil {
					b.Fatal(err)
				}
				b.Cleanup(file.close)
				conn := UnixConn{file: file, network: kind.network, connected: true}
				endpoints[i] = cancellableLoadedEndpoint(b.Context(), peer, file, conn.Read, conn.Write)
			} else {
				original := os.NewFile(uintptr(pair[0]), "benchmark socket")
				conn, err := net.FileConn(original)
				_ = original.Close()
				if err != nil {
					b.Fatal(err)
				}
				b.Cleanup(func() { _ = conn.Close() })
				endpoints[i] = standardLoadedEndpoint(b, peer, conn.(*net.UnixConn))
			}
		}
	}
	return endpoints
}

func openLoadedPipe(b *testing.B, cancellable, write bool) loadedEndpoint {
	b.Helper()
	var pair [2]int
	if err := unix.Pipe2(pair[:], unix.O_CLOEXEC); err != nil {
		b.Fatal(err)
	}
	if write {
		pair[0], pair[1] = pair[1], pair[0]
	}
	peer := os.NewFile(uintptr(pair[1]), "benchmark pipe peer")
	b.Cleanup(func() { _ = peer.Close() })
	if cancellable {
		file, err := newFile(pair[0])
		if err != nil {
			b.Fatal(err)
		}
		b.Cleanup(file.close)
		pipe := Pipe{file: file}
		return cancellableLoadedEndpoint(b.Context(), peer, file, pipe.Read, pipe.Write)
	}
	if err := unix.SetNonblock(pair[0], true); err != nil {
		_ = unix.Close(pair[0])
		b.Fatal(err)
	}
	file := os.NewFile(uintptr(pair[0]), "benchmark pipe")
	b.Cleanup(func() { _ = file.Close() })
	return standardLoadedEndpoint(b, peer, file)
}

func standardLoadedEndpoint(b *testing.B, peer *os.File, conn interface {
	io.ReadWriter
	syscall.Conn
}) loadedEndpoint {
	b.Helper()
	raw, err := conn.SyscallConn()
	if err != nil {
		b.Fatal(err)
	}
	return loadedEndpoint{
		peer: peer, read: conn.Read, write: conn.Write,
		waitRead: func(data []byte, afterEAGAIN func() error) (int, error) {
			read := readAfterEAGAIN(data, afterEAGAIN)
			var result error
			err := raw.Read(func(fd uintptr) bool {
				for {
					result = read(int(fd))
					if result != unix.EINTR {
						return result != unix.EAGAIN
					}
				}
			})
			if err != nil {
				return 0, err
			}
			if result != nil {
				return 0, result
			}
			return len(data), nil
		},
	}
}

func cancellableLoadedEndpoint(ctx context.Context, peer *os.File, file *file, read, write func(context.Context, []byte) (int, error)) loadedEndpoint {
	return loadedEndpoint{
		peer:  peer,
		read:  func(data []byte) (int, error) { return read(ctx, data) },
		write: func(data []byte) (int, error) { return write(ctx, data) },
		waitRead: func(data []byte, afterEAGAIN func() error) (int, error) {
			read := readAfterEAGAIN(data, afterEAGAIN)
			err := file.operate(ctx, &file.readDirection, read)
			if err != nil {
				return 0, err
			}
			return len(data), nil
		},
	}
}

func readAfterEAGAIN(data []byte, afterEAGAIN func() error) func(int) error {
	requested := false
	return func(fd int) error {
		n, err := unix.Read(fd, data)
		if err == unix.EAGAIN && !requested {
			requested = true
			if err := afterEAGAIN(); err != nil {
				return err
			}
		}
		if err == nil && n != len(data) {
			return io.ErrUnexpectedEOF
		}
		return err
	}
}

func benchmarkLoadedReady(b *testing.B, endpoints []loadedEndpoint, write bool) {
	var data [1]byte
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; {
		count := min(loadedBatch, b.N-i)
		if !write {
			b.StopTimer()
			for j := range count {
				if _, err := endpoints[(i+j)%len(endpoints)].peer.Write(data[:]); err != nil {
					b.Fatal(err)
				}
			}
			b.StartTimer()
		}
		for j := range count {
			endpoint := endpoints[(i+j)%len(endpoints)]
			operation := endpoint.read
			if write {
				operation = endpoint.write
			}
			if n, err := operation(data[:]); n != 1 || err != nil {
				b.Fatalf("transfer returned %d, %v", n, err)
			}
		}
		if write {
			b.StopTimer()
			for j := range count {
				if _, err := io.ReadFull(endpoints[(i+j)%len(endpoints)].peer, data[:]); err != nil {
					b.Fatal(err)
				}
			}
			b.StartTimer()
		}
		i += count
	}
	b.ReportMetric(loadedDescriptors, "fds")
}

func benchmarkLoadedWaitRead(b *testing.B, endpoints []loadedEndpoint) {
	// The writer gets a request only after the reader sees EAGAIN. Measure
	// the rendezvous, the peer's write, and the reader's retry together.
	requests := make(chan *os.File)
	writer := scope.SpawnGlobal(func(ctx context.Context) error {
		var data [1]byte
		for {
			peer, err := utils.Recv(ctx, requests)
			if err != nil {
				return nil
			}
			if _, err := peer.Write(data[:]); err != nil {
				_ = peer.Close()
				return fmt.Errorf("Write(benchmark peer): %w", err)
			}
		}
	})
	defer func() {
		if err := writer.Terminate(); err != nil {
			b.Error(err)
		}
	}()
	var data [1]byte
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		endpoint := endpoints[i%len(endpoints)]
		requested := false
		n, err := endpoint.waitRead(data[:], func() error {
			requested = true
			return utils.Send(b.Context(), requests, endpoint.peer)
		})
		if n != 1 || err != nil || !requested {
			b.Fatalf("waiting read returned %d, %v, writer requested: %t", n, err, requested)
		}
	}
	b.StopTimer()
	b.ReportMetric(loadedDescriptors, "fds")
}

type loadedListener struct {
	addr     net.Addr
	close    func()
	accept   func() (interface{ Close() }, error)
	endpoint func(*os.File) loadedEndpoint
}

// Convert standard connections by pointer so adapting Close adds no allocation
// to the timed accept.
type loadedTCPConn net.TCPConn
type loadedUnixConn net.UnixConn

func (c *loadedTCPConn) Close()  { _ = (*net.TCPConn)(c).Close() }
func (c *loadedUnixConn) Close() { _ = (*net.UnixConn)(c).Close() }

func openLoadedListener(b *testing.B, kind loadedSocket, cancellable bool, path string) loadedListener {
	b.Helper()
	ctx := b.Context()
	if kind.name == "tcp" {
		if cancellable {
			listener, err := ListenTCP(kind.network, tcpBenchmarkAddress)
			if err != nil {
				b.Fatal(err)
			}
			return loadedListener{
				addr: listener.Addr(), close: listener.Close,
				accept: func() (interface{ Close() }, error) { return listener.Accept(ctx) },
				endpoint: func(peer *os.File) loadedEndpoint {
					conn, err := listener.Accept(ctx)
					if err != nil {
						b.Fatal(err)
					}
					b.Cleanup(conn.Close)
					return cancellableLoadedEndpoint(ctx, peer, conn.file, conn.Read, conn.Write)
				},
			}
		}
		listener, err := net.ListenTCP(kind.network, &tcpBenchmarkAddress)
		if err != nil {
			b.Fatal(err)
		}
		return loadedListener{
			addr: listener.Addr(), close: func() { _ = listener.Close() },
			accept: func() (interface{ Close() }, error) {
				conn, err := listener.AcceptTCP()
				return (*loadedTCPConn)(conn), err
			},
			endpoint: func(peer *os.File) loadedEndpoint {
				conn, err := listener.AcceptTCP()
				if err != nil {
					b.Fatal(err)
				}
				b.Cleanup(func() { _ = conn.Close() })
				return standardLoadedEndpoint(b, peer, conn)
			},
		}
	}
	addr := net.UnixAddr{Name: path, Net: kind.network}
	if cancellable {
		listener, err := ListenUnix(kind.network, addr)
		if err != nil {
			b.Fatal(err)
		}
		return loadedListener{
			addr: listener.Addr(), close: listener.Close,
			accept: func() (interface{ Close() }, error) { return listener.Accept(ctx) },
		}
	}
	listener, err := net.ListenUnix(kind.network, &addr)
	if err != nil {
		b.Fatal(err)
	}
	return loadedListener{
		addr: listener.Addr(), close: func() { _ = listener.Close() },
		accept: func() (interface{ Close() }, error) {
			conn, err := listener.AcceptUnix()
			return (*loadedUnixConn)(conn), err
		},
	}
}

func connectLoadedPeer(b *testing.B, kind loadedSocket, addr net.Addr) *os.File {
	b.Helper()
	family := unix.AF_UNIX
	var dest unix.Sockaddr
	switch addr := addr.(type) {
	case *net.TCPAddr:
		family = unix.AF_INET
		dest = &unix.SockaddrInet4{Port: addr.Port, Addr: [4]byte{127, 0, 0, 1}}
	case *net.UnixAddr:
		dest = &unix.SockaddrUnix{Name: addr.Name}
	default:
		b.Fatalf("unexpected listener address %T", addr)
	}
	descriptor, err := unix.Socket(family, kind.kind|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		b.Fatal(err)
	}
	if err := unix.Connect(descriptor, dest); err != nil {
		_ = unix.Close(descriptor)
		b.Fatal(err)
	}
	return os.NewFile(uintptr(descriptor), "benchmark socket peer")
}

func benchmarkLoadedAccept(b *testing.B, kind loadedSocket, cancellable bool) {
	dir := b.TempDir()
	listeners := make([]loadedListener, loadedDescriptors)
	for i := range listeners {
		listener := openLoadedListener(b, kind, cancellable, filepath.Join(dir, fmt.Sprint(i)))
		b.Cleanup(listener.close)
		listeners[i] = listener
	}
	var peers [loadedBatch]*os.File
	var accepted [loadedBatch]interface{ Close() }
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; {
		b.StopTimer()
		count := min(loadedBatch, b.N-i)
		for j := range count {
			peers[j] = connectLoadedPeer(b, kind, listeners[(i+j)%len(listeners)].addr)
		}
		b.StartTimer()
		for j := range count {
			conn, err := listeners[(i+j)%len(listeners)].accept()
			if err != nil {
				b.Fatal(err)
			}
			accepted[j] = conn
		}
		b.StopTimer()
		for j := range count {
			accepted[j].Close()
			_ = peers[j].Close()
		}
		i += count
	}
	b.ReportMetric(loadedDescriptors, "fds")
}
