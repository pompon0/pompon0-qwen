package io_test

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	qwenio "github.com/pompon0/pompon0-qwen/io"
	"github.com/pompon0/pompon0-qwen/utils"
	"golang.org/x/sys/unix"
)

const batchSize = 32

type transfer func([]byte) (int, error)

func benchmarkRead(b *testing.B, source syscall.Conn, peer io.Writer, read transfer) {
	raw, err := source.SyscallConn()
	if err != nil {
		b.Fatal(err)
	}
	var queued [batchSize]byte
	var data [1]byte
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; {
		b.StopTimer()
		count := min(batchSize, b.N-i)
		if n, err := peer.Write(queued[:count]); n != count || err != nil {
			b.Fatalf("preload: got %d bytes, %v", n, err)
		}
		var available int
		var queueErr error
		if err := raw.Control(func(fd uintptr) {
			available, queueErr = unix.IoctlGetInt(int(fd), unix.TIOCINQ)
		}); err != nil {
			b.Fatal(err)
		}
		if queueErr != nil || available < count {
			b.Fatalf("preload: %d bytes readable, want at least %d, error %v", available, count, queueErr)
		}

		b.StartTimer()
		for range count {
			if n, err := read(data[:]); n != len(data) || err != nil {
				b.Fatalf("read: got %d bytes, %v", n, err)
			}
		}
		i += count
	}
}

func benchmarkWrite(b *testing.B, peer io.Reader, write transfer) {
	var data [1]byte
	var drained [batchSize]byte
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; {
		count := min(batchSize, b.N-i)
		for range count {
			if n, err := write(data[:]); n != len(data) || err != nil {
				b.Fatalf("write: got %d bytes, %v", n, err)
			}
		}
		b.StopTimer()
		if _, err := io.ReadFull(peer, drained[:count]); err != nil {
			b.Fatal(err)
		}
		i += count
		b.StartTimer()
	}
}

func benchmarkAccept[T any](b *testing.B, addr net.Addr, accept func() (T, error), closeConn func(T)) {
	var clients [batchSize]net.Conn
	var accepted [batchSize]T
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; {
		b.StopTimer()
		count := min(batchSize, b.N-i)
		for j := range count {
			var err error
			clients[j], err = net.DialTimeout(addr.Network(), addr.String(), time.Second)
			if err != nil {
				b.Fatal(err)
			}
		}

		b.StartTimer()
		for j := range count {
			var err error
			accepted[j], err = accept()
			if err != nil {
				b.Fatal(err)
			}
		}

		b.StopTimer()
		for j := range count {
			closeConn(accepted[j])
			clients[j].Close()
		}
		i += count
		b.StartTimer()
	}
}

func benchmarkTransfers(b *testing.B, name string, source syscall.Conn, feed io.Writer, drain io.Reader, standardRead, cancellableRead, standardWrite, cancellableWrite transfer) {
	b.Run(name+"/Read/standard", func(b *testing.B) { benchmarkRead(b, source, feed, standardRead) })
	b.Run(name+"/Read/cancellable", func(b *testing.B) { benchmarkRead(b, source, feed, cancellableRead) })
	b.Run(name+"/Write/standard", func(b *testing.B) { benchmarkWrite(b, drain, standardWrite) })
	b.Run(name+"/Write/cancellable", func(b *testing.B) { benchmarkWrite(b, drain, cancellableWrite) })
}

// benchmarkUnixTransferStages breaks down the ready I/O cost on the same socket
// used for the standard and cancellable benchmarks.
func benchmarkUnixTransferStages(b *testing.B, conn, peer *net.UnixConn) {
	raw, err := conn.SyscallConn()
	if err != nil {
		b.Fatal(err)
	}
	var original uintptr
	if err := raw.Control(func(fd uintptr) { original = fd }); err != nil {
		b.Fatal(err)
	}
	rawDuplicate := func(operation func(int, []byte) (int, error)) transfer {
		return func(data []byte) (int, error) {
			// The benchmark owns conn and keeps it open for the entire run.
			fd, err := unix.FcntlInt(original, unix.F_DUPFD_CLOEXEC, 0)
			if err != nil {
				return 0, err
			}
			defer unix.Close(fd)
			return operation(fd, data)
		}
	}
	pollableDuplicate := func(wait func(syscall.RawConn, func(uintptr) bool) error, operation func(int, []byte) (int, error)) transfer {
		return func(data []byte) (int, error) {
			var fd int
			var opErr error
			if err := raw.Control(func(source uintptr) {
				fd, opErr = unix.FcntlInt(source, unix.F_DUPFD_CLOEXEC, 0)
			}); err != nil {
				return 0, err
			}
			if opErr != nil {
				return 0, opErr
			}
			file := os.NewFile(uintptr(fd), "benchmark socket")
			defer file.Close()
			pollable, err := file.SyscallConn()
			if err != nil {
				return 0, err
			}
			var n int
			if err := wait(pollable, func(fd uintptr) bool {
				n, opErr = operation(int(fd), data)
				return opErr != unix.EAGAIN
			}); err != nil {
				return 0, err
			}
			return n, opErr
		}
	}
	b.Run("byte/Read/raw-dup", func(b *testing.B) {
		benchmarkRead(b, conn, peer, rawDuplicate(unix.Read))
	})
	b.Run("byte/Read/pollable-dup", func(b *testing.B) {
		benchmarkRead(b, conn, peer, pollableDuplicate(syscall.RawConn.Read, unix.Read))
	})
	b.Run("byte/Write/raw-dup", func(b *testing.B) {
		benchmarkWrite(b, peer, rawDuplicate(unix.Write))
	})
	b.Run("byte/Write/pollable-dup", func(b *testing.B) {
		benchmarkWrite(b, peer, pollableDuplicate(syscall.RawConn.Write, unix.Write))
	})
}

func fromBenchmarkFD[T any](source syscall.Conn, fromFD func(int) (T, error)) (value T, err error) {
	raw, err := source.SyscallConn()
	if err != nil {
		return value, err
	}
	controlErr := raw.Control(func(fd uintptr) { value, err = fromFD(int(fd)) })
	if controlErr != nil {
		return value, controlErr
	}
	return value, err
}

func BenchmarkReadyIO(b *testing.B) {
	ctx, cancel := context.WithCancel(b.Context())
	defer cancel()

	b.Run("pipe", func(b *testing.B) {
		reader, writer, err := os.Pipe()
		if err != nil {
			b.Fatal(err)
		}
		defer reader.Close()
		defer writer.Close()
		readPipe, err := fromBenchmarkFD(reader, qwenio.PipeFromFD)
		if err != nil {
			b.Fatal(err)
		}
		defer readPipe.Close()
		writePipe, err := fromBenchmarkFD(writer, qwenio.PipeFromFD)
		if err != nil {
			b.Fatal(err)
		}
		defer writePipe.Close()
		benchmarkTransfers(b, "byte", reader, writer, reader,
			reader.Read, func(data []byte) (int, error) { return readPipe.Read(ctx, data) },
			writer.Write, func(data []byte) (int, error) { return writePipe.Write(ctx, data) })
	})

	b.Run("unix", func(b *testing.B) {
		listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(b.TempDir(), "rpc.sock"), Net: "unix"})
		if err != nil {
			b.Fatal(err)
		}
		defer listener.Close()
		peer, err := net.DialUnix("unix", nil, listener.Addr().(*net.UnixAddr))
		if err != nil {
			b.Fatal(err)
		}
		defer peer.Close()
		conn, err := listener.AcceptUnix()
		if err != nil {
			b.Fatal(err)
		}
		defer conn.Close()
		wrappedConn, err := fromBenchmarkFD(conn, qwenio.UnixConnFromFD)
		if err != nil {
			b.Fatal(err)
		}
		defer wrappedConn.Close()
		benchmarkTransfers(b, "byte", conn, peer, peer,
			conn.Read, func(data []byte) (int, error) { return wrappedConn.Read(ctx, data) },
			conn.Write, func(data []byte) (int, error) { return wrappedConn.Write(ctx, data) })
		benchmarkUnixTransferStages(b, conn, peer)
		benchmarkTransfers(b, "message", conn, peer, peer,
			func(data []byte) (int, error) { n, _, _, _, err := conn.ReadMsgUnix(data, nil); return n, err },
			func(data []byte) (int, error) {
				n, _, _, _, err := wrappedConn.ReadMsg(ctx, data, 0)
				return n, err
			},
			func(data []byte) (int, error) { n, _, err := conn.WriteMsgUnix(data, nil, nil); return n, err },
			func(data []byte) (int, error) {
				n, err := wrappedConn.WriteMsg(ctx, data, qwenio.UnixControl{}, utils.None[net.UnixAddr]())
				return n, err
			})
		b.Run("Accept/standard", func(b *testing.B) {
			benchmarkAccept(b, listener.Addr(), listener.AcceptUnix, func(conn *net.UnixConn) { _ = conn.Close() })
		})
		b.Run("Accept/cancellable", func(b *testing.B) {
			listener, err := qwenio.ListenUnix("unix", net.UnixAddr{Name: filepath.Join(b.TempDir(), "rpc.sock"), Net: "unix"})
			if err != nil {
				b.Fatal(err)
			}
			defer listener.Close()
			benchmarkAccept(b, listener.Addr(), func() (*qwenio.UnixConn, error) { return listener.Accept(ctx) }, (*qwenio.UnixConn).Close)
		})
	})

	b.Run("tcp", func(b *testing.B) {
		listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			b.Fatal(err)
		}
		defer listener.Close()
		peer, err := net.DialTCP("tcp4", nil, listener.Addr().(*net.TCPAddr))
		if err != nil {
			b.Fatal(err)
		}
		defer peer.Close()
		conn, err := listener.AcceptTCP()
		if err != nil {
			b.Fatal(err)
		}
		defer conn.Close()
		wrappedConn, err := fromBenchmarkFD(conn, qwenio.TCPConnFromFD)
		if err != nil {
			b.Fatal(err)
		}
		defer wrappedConn.Close()
		benchmarkTransfers(b, "byte", conn, peer, peer,
			conn.Read, func(data []byte) (int, error) { return wrappedConn.Read(ctx, data) },
			conn.Write, func(data []byte) (int, error) { return wrappedConn.Write(ctx, data) })
		b.Run("Accept/standard", func(b *testing.B) {
			benchmarkAccept(b, listener.Addr(), listener.AcceptTCP, func(conn *net.TCPConn) { _ = conn.Close() })
		})
		b.Run("Accept/cancellable", func(b *testing.B) {
			listener, err := qwenio.ListenTCP("tcp4", net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				b.Fatal(err)
			}
			defer listener.Close()
			benchmarkAccept(b, listener.Addr(), func() (*qwenio.TCPConn, error) { return listener.Accept(ctx) }, (*qwenio.TCPConn).Close)
		})
	})
}
