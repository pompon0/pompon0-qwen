package fd

import (
	"context"
	"fmt"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// File provides context-cancellable operations on a nonblocking file descriptor.
type File struct {
	*os.File
}

// Read reads bytes and optionally treats a zero-byte result as EOF.
func (f File) Read(ctx context.Context, data []byte, zeroReadIsEOF bool) (int, error) {
	if len(data) == 0 {
		return 0, ctx.Err()
	}
	var n int
	err := f.Operate(ctx, ReadReady, func(fd int) error {
		count, err := unix.Read(fd, data)
		n = max(count, 0)
		return err
	})
	if err != nil {
		return n, fmt.Errorf("Read(%s): %w", f.Name(), err)
	}
	if n == 0 && zeroReadIsEOF {
		return 0, io.EOF
	}
	return n, nil
}

// Write sends one message or writes the full byte stream when stream is true.
func (f File) Write(ctx context.Context, data []byte, stream bool) (int, error) {
	if len(data) == 0 && stream {
		return 0, ctx.Err()
	}
	var n int
	err := f.Operate(ctx, WriteReady, func(fd int) error {
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			count, err := unix.Write(fd, data[n:])
			n += max(count, 0)
			if err != nil || n == len(data) {
				return err
			}
			if !stream || count == 0 {
				return io.ErrShortWrite
			}
		}
	})
	if err != nil {
		return n, fmt.Errorf("Write(%s): %w", f.Name(), err)
	}
	return n, nil
}

// Accept accepts a connection on a listening socket.
func (f File) Accept(ctx context.Context) (File, error) {
	var accepted int
	err := f.Operate(ctx, ReadReady, func(fd int) error {
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			var err error
			accepted, _, err = unix.Accept4(fd, unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC)
			if err != unix.ECONNABORTED {
				return err
			}
		}
	})
	if err != nil {
		return File{}, fmt.Errorf("Accept4(): %w", err)
	}
	return File{File: os.NewFile(uintptr(accepted), "accepted socket")}, nil
}
