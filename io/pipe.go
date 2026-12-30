package io

import (
	"context"
	"fmt"
	"os"

	"github.com/pompon0/pompon0-qwen/io/internal/fd"
	"golang.org/x/sys/unix"
)

// Pipe borrows a pipe file. An operation that needs to wait owns its duplicate.
type Pipe struct {
	file fd.File
}

// PipeFromFile borrows one end of a nonblocking anonymous pipe or open FIFO.
// The caller must keep the original descriptor nonblocking while using Pipe.
func PipeFromFile(file *os.File) (Pipe, error) {
	info, err := file.Stat()
	if err != nil {
		return Pipe{}, fmt.Errorf("Stat(pipe): %w", err)
	}
	if info.Mode()&os.ModeNamedPipe == 0 {
		return Pipe{}, fmt.Errorf("file %q is not a pipe or FIFO", file.Name())
	}
	raw, err := file.SyscallConn()
	if err != nil {
		return Pipe{}, fmt.Errorf("SyscallConn(pipe): %w", err)
	}
	var flags int
	var flagErr error
	if err := raw.Control(func(fd uintptr) {
		flags, flagErr = unix.FcntlInt(fd, unix.F_GETFL, 0)
	}); err != nil {
		return Pipe{}, fmt.Errorf("Control(pipe): %w", err)
	}
	if flagErr != nil {
		return Pipe{}, fmt.Errorf("FcntlInt(pipe, F_GETFL): %w", flagErr)
	}
	if flags&unix.O_NONBLOCK == 0 {
		return Pipe{}, fmt.Errorf("pipe %q must be nonblocking", file.Name())
	}
	return Pipe{file: fd.File{File: file}}, nil
}

// Read reads up to len(data) bytes. Context cancellation closes the duplicate.
func (p Pipe) Read(ctx context.Context, data []byte) (int, error) {
	return p.file.Read(ctx, data, true)
}

// Write writes the full buffer or returns the number of bytes written and an error.
func (p Pipe) Write(ctx context.Context, data []byte) (int, error) {
	return p.file.Write(ctx, data, true)
}
