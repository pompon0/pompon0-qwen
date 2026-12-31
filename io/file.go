package io

import (
	"context"
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/pompon0/pompon0-qwen/utils"
	"golang.org/x/sys/unix"
)

// file owns a nonblocking descriptor and provides context-cancellable I/O.
// A file must not be copied. The caller must close it explicitly.
type file struct {
	descriptor     int
	readDirection  directionState
	writeDirection directionState

	// Attempts hold ioMu to pin the descriptor and check closed.
	ioMu   sync.RWMutex
	closed bool
}

type directionState struct {
	mu    chan struct{} // A context-cancellable mutex for operations in this direction.
	ready chan struct{} // Stays open so late poller notifications can be sent safely.
}

func newDirectionState() directionState {
	return directionState{mu: make(chan struct{}, 1), ready: make(chan struct{}, 1)}
}

func (d *directionState) notify() {
	_ = utils.SendOrDrop(d.ready, struct{}{})
}

func (f *file) notify(events uint32) {
	if events&(unix.EPOLLIN|unix.EPOLLRDHUP|unix.EPOLLHUP|unix.EPOLLERR) != 0 {
		f.readDirection.notify()
	}
	if events&(unix.EPOLLOUT|unix.EPOLLHUP|unix.EPOLLERR) != 0 {
		f.writeDirection.notify()
	}
}

// newFile takes ownership of a raw descriptor, including on error, sets
// nonblocking mode, and registers it with the poller.
func newFile(descriptor int) (*file, error) {
	if err := unix.SetNonblock(descriptor, true); err != nil {
		_ = unix.Close(descriptor)
		return nil, fmt.Errorf("SetNonblock(descriptor): %w", err)
	}
	entry, err := global.add(descriptor)
	if err != nil {
		_ = unix.Close(descriptor)
		return nil, err
	}
	return entry, nil
}

// dupFile gives the caller an independently owned close-on-exec descriptor.
func (f *file) dupFile(name string) (*os.File, error) {
	var duplicate int
	err := f.try(func(descriptor int) error {
		var err error
		duplicate, err = unix.FcntlInt(uintptr(descriptor), unix.F_DUPFD_CLOEXEC, 0)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("FcntlInt(F_DUPFD_CLOEXEC, %s): %w", name, err)
	}
	return os.NewFile(uintptr(duplicate), name), nil
}

// read reads bytes and optionally treats a zero-byte result as EOF.
func (f *file) read(ctx context.Context, data []byte, zeroReadIsEOF bool) (int, error) {
	if len(data) == 0 {
		return 0, ctx.Err()
	}
	var n int
	err := f.operate(ctx, &f.readDirection, func(fd int) error {
		count, err := unix.Read(fd, data)
		n = max(count, 0)
		return err
	})
	if err != nil {
		return n, fmt.Errorf("Read(fd=%d): %w", f.descriptor, err)
	}
	if n == 0 && zeroReadIsEOF {
		return 0, io.EOF
	}
	return n, nil
}

// write sends one message or writes the full byte stream when stream is true.
func (f *file) write(ctx context.Context, data []byte, stream bool) (int, error) {
	if len(data) == 0 && stream {
		return 0, ctx.Err()
	}
	var n int
	err := f.operate(ctx, &f.writeDirection, func(fd int) error {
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
		return n, fmt.Errorf("Write(fd=%d): %w", f.descriptor, err)
	}
	return n, nil
}

// accept accepts a connection on a listening socket.
func (f *file) accept(ctx context.Context) (*file, error) {
	var accepted int
	err := f.operate(ctx, &f.readDirection, func(fd int) error {
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			var err error
			accepted, _, err = unix.Accept4(fd, unix.SOCK_CLOEXEC)
			if err != unix.ECONNABORTED {
				return err
			}
		}
	})
	if err != nil {
		return nil, fmt.Errorf("Accept4(): %w", err)
	}
	return newFile(accepted)
}

// close unregisters and closes the descriptor. Repeated calls have no effect.
func (f *file) close() {
	f.ioMu.Lock()
	defer f.ioMu.Unlock()
	slot, ok := global.pages.Load().slot(f.descriptor).Get()
	if !ok || !slot.CompareAndSwap(f, nil) {
		return
	}
	f.closed = true
	f.readDirection.notify()
	f.writeDirection.notify()

	// Delete explicitly because an imported descriptor's original owner may
	// still hold the same open file description.
	err := unix.EpollCtl(global.epollFD, unix.EPOLL_CTL_DEL, f.descriptor, &unix.EpollEvent{})
	// Linux releases the descriptor even when close reports an I/O error.
	_ = unix.Close(f.descriptor)
	if err != nil {
		panic(fmt.Errorf("EpollCtl(DEL fd=%d): %w", f.descriptor, err))
	}
}

// operate attempts a nonblocking syscall and waits for readiness on EAGAIN.
// The direction must belong to f. Cancellation is checked before each call
// to try, which retries EINTR immediately.
// The attempt must retain any partial progress.
// The descriptor is pinned during each attempt.
func (f *file) operate(ctx context.Context, d *directionState, attempt func(int) error) error {
	if err := utils.Send(ctx, d.mu, struct{}{}); err != nil {
		return err
	}
	defer func() { <-d.mu }()

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := f.try(attempt); err != unix.EAGAIN {
			return err
		}
		if _, err := utils.Recv(ctx, d.ready); err != nil {
			return err
		}
	}
}

func (f *file) try(attempt func(int) error) error {
	f.ioMu.RLock()
	defer f.ioMu.RUnlock()
	if f.closed {
		return os.ErrClosed
	}
	for {
		if err := attempt(f.descriptor); err != unix.EINTR {
			return err
		}
	}
}
