package io

import (
	"context"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// Pipe owns one end of a nonblocking pipe or FIFO.
type Pipe struct {
	file *file
}

// NewPipe creates a nonblocking pipe and returns its read and write ends.
// The caller owns both ends and must close each one.
func NewPipe() (reader, writer Pipe, err error) {
	var descriptors [2]int
	if err := unix.Pipe2(descriptors[:], unix.O_NONBLOCK|unix.O_CLOEXEC); err != nil {
		return Pipe{}, Pipe{}, fmt.Errorf("Pipe2(): %w", err)
	}
	readFile, err := newFile(descriptors[0])
	if err != nil {
		_ = unix.Close(descriptors[1])
		return Pipe{}, Pipe{}, fmt.Errorf("newFile(pipe reader): %w", err)
	}
	writeFile, err := newFile(descriptors[1])
	if err != nil {
		readFile.close()
		return Pipe{}, Pipe{}, fmt.Errorf("newFile(pipe writer): %w", err)
	}
	return Pipe{file: readFile}, Pipe{file: writeFile}, nil
}

// PipeFromFD duplicates an existing nonblocking pipe or FIFO descriptor.
// The caller retains ownership of the original descriptor.
func PipeFromFD(descriptor int) (Pipe, error) {
	duplicate, err := duplicateNonblocking(descriptor)
	if err != nil {
		return Pipe{}, err
	}
	var info unix.Stat_t
	if err := unix.Fstat(duplicate, &info); err != nil {
		_ = unix.Close(duplicate)
		return Pipe{}, fmt.Errorf("Fstat(pipe): %w", err)
	}
	if info.Mode&unix.S_IFMT != unix.S_IFIFO {
		_ = unix.Close(duplicate)
		return Pipe{}, fmt.Errorf("descriptor %d is not a pipe or FIFO", descriptor)
	}
	file, err := newFile(duplicate)
	if err != nil {
		return Pipe{}, err
	}
	return Pipe{file: file}, nil
}

func (p Pipe) Close() {
	p.file.close()
}

// File returns a nonblocking duplicate owned by the caller. The two
// descriptors share file status flags. Keep O_NONBLOCK set.
func (p Pipe) File() (*os.File, error) {
	return p.file.dupFile("pipe")
}

// Read reads up to len(data) bytes and waits for readiness until ctx is canceled.
func (p Pipe) Read(ctx context.Context, data []byte) (int, error) {
	return p.file.read(ctx, data, true)
}

// Write writes the full buffer or returns the number of bytes written and an error.
func (p Pipe) Write(ctx context.Context, data []byte) (int, error) {
	return p.file.write(ctx, data, true)
}
