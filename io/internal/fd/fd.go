// Package fd scopes a cancellable operation on a pollable descriptor.
package fd

import (
	"context"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// Readiness selects which event the poller waits for when a syscall would block.
type Readiness bool

const (
	ReadReady  Readiness = false
	WriteReady Readiness = true
)

// Operate requires source to stay nonblocking for the duration of the call.
// It first attempts the operation on source without changing or closing
// it. If the syscall would block, Operate duplicates source and waits on the
// duplicate. Pass ReadReady for reads and accepts, or
// WriteReady for writes.
//
// operation makes a nonblocking syscall attempt and captures its results in
// the caller's variables. Return EINTR to retry immediately or EAGAIN to wait
// for readiness. Any other result, including nil, ends the operation. Because
// operation may run more than once, it must retain any partial progress.
//
// On cancellation, AfterFunc closes the duplicate, waking a pending poller
// wait. Operate waits for that close before returning. An interrupted wait
// returns ctx.Err(); a completed syscall keeps its own result.
func (f File) Operate(ctx context.Context, readiness Readiness, attempt func(int) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	op := operation{duplicate: -1}
	retry := func(fd int) error { return retryInterrupted(ctx, fd, attempt) }
	err := controlFile(f.File, func(fd uintptr) { op.run(fd, retry) })
	return op.finish(ctx, err, readiness, retry)
}

type operation struct {
	duplicate int
	err       error
}

func retryInterrupted(ctx context.Context, fd int, attempt func(int) error) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := attempt(fd); err != unix.EINTR {
			return err
		}
	}
}

func (op *operation) run(original uintptr, attempt func(int) error) {
	op.err = attempt(int(original))
	if op.err != unix.EAGAIN {
		return
	}
	// Control keeps original valid until we finish duplicating it.
	fd, err := unix.FcntlInt(original, unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		op.err = fmt.Errorf("FcntlInt(F_DUPFD_CLOEXEC): %w", err)
		return
	}
	op.duplicate = fd
}

func (op operation) finish(ctx context.Context, controlErr error, readiness Readiness, attempt func(int) error) error {
	if controlErr != nil {
		return fmt.Errorf("Control(descriptor): %w", controlErr)
	}
	if op.duplicate < 0 {
		return op.err
	}
	return waitOnDuplicate(ctx, op.duplicate, readiness, attempt)
}

// Keep SyscallConn next to Control so the compiler can see the concrete
// RawConn implementation and keep the callback on the stack.
func controlFile(source *os.File, operation func(uintptr)) error {
	raw, err := source.SyscallConn()
	if err != nil {
		return fmt.Errorf("SyscallConn(): %w", err)
	}
	return raw.Control(operation)
}

func waitOnDuplicate(ctx context.Context, duplicate int, readiness Readiness, attempt func(int) error) error {
	file := os.NewFile(uintptr(duplicate), "descriptor operation")
	raw, err := file.SyscallConn()
	if err != nil {
		file.Close()
		return fmt.Errorf("SyscallConn(descriptor operation): %w", err)
	}
	closed := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(closed)
		_ = file.Close()
	})
	defer func() {
		if stop() {
			_ = file.Close()
			return
		}
		<-closed
	}()
	if err := ctx.Err(); err != nil {
		return err
	}
	var opErr error
	// Returning false asks Go's poller to wait and retry the callback.
	retry := func(fd uintptr) bool {
		opErr = attempt(int(fd))
		return opErr != unix.EAGAIN
	}
	if readiness == WriteReady {
		err = raw.Write(retry)
	} else {
		err = raw.Read(retry)
	}
	if err != nil {
		// RawConn can return the poller's closed-file error directly.
		// Syscall errors are captured separately in opErr.
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("wait(descriptor operation): %w", err)
	}
	return opErr
}
