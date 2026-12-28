package process

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"syscall"

	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/scope"
	"golang.org/x/sys/unix"
)

// SignalError reports a signal received directly by the launcher.
type SignalError syscall.Signal

func (e SignalError) Error() string { return fmt.Sprintf("received %s", syscall.Signal(e)) }

func (e SignalError) ExitCode() int { return 128 + int(e) }

// ExitCode extracts a shell exit code from an error chain.
func ExitCode(err error) (int, bool) {
	exit, ok := errors.AsType[interface {
		error
		ExitCode() int
	}](err)
	if !ok {
		return 0, false
	}
	if processExit, ok := exit.(*exec.ExitError); ok {
		if status, ok := processExit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return 128 + int(status.Signal()), true
		}
	}
	return exit.ExitCode(), true
}

// MarkInheritedFilesCloseOnExec marks every open FD above stderr at startup.
// Close-on-exec leaves the FD usable in this process and closes it when a child
// execs another program. Go's exec.Cmd can otherwise pass through inherited FDs
// even when they are absent from ExtraFiles.
//
// The sweep only affects FDs that are already open. Go's file, pipe, and socket
// APIs set close-on-exec when creating FDs. Raw syscalls must request it
// atomically, such as with O_CLOEXEC, MFD_CLOEXEC, or MSG_CMSG_CLOEXEC.
//
// On Linux, Go creates the child with clone or clone3. The child remaps its
// descriptors before calling execve. ExtraFiles[i] becomes FD 3+i, regardless
// of its number in the parent. The child moves any FDs it still needs out of the
// way, then uses dup3 with flags 0 to map each FD without close-on-exec. If an FD
// is already at its target number, the child clears close-on-exec on it directly.
// The parent's descriptor table stays untouched.
//
// The launcher uses the first ExtraFiles slot for the internal request. The
// receiving process marks FD 3 again at startup, then reads and closes it.
func MarkInheritedFilesCloseOnExec() error {
	if err := unix.CloseRange(3, ^uint(0), unix.CLOSE_RANGE_CLOEXEC); err != nil {
		return fmt.Errorf("CloseRange(inherited descriptors, CLOEXEC): %w", err)
	}
	return nil
}

func RunInterruptible(ctx context.Context, run func(context.Context) error) error {
	signals := make(chan os.Signal, 1)
	// Handle SIGTERM so cancellation can stop and reap children, join scoped
	// tasks, and remove temporary files before exiting. Linux does not normally
	// kill children when a parent exits. The container also needs explicit
	// removal if its attached CLI exits before the workload does.
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	return scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error {
			sig, err := utils.Recv(ctx, signals)
			if err != nil {
				return utils.IgnoreCancel(err)
			}
			return SignalError(sig.(syscall.Signal))
		})
		return run(ctx)
	})
}
