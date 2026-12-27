package terminal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/scope"
	"golang.org/x/sys/unix"
)

// Mode selects the slave's terminal processing.
type Mode int

const (
	// WorkloadMode keeps line processing enabled.
	WorkloadMode Mode = iota
	// TransportMode carries bytes without line processing.
	TransportMode
)

func openMaster() (master, error) {
	file, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NONBLOCK|unix.O_NOCTTY, 0)
	if err != nil {
		return master{}, err
	}
	return master{file}, nil
}

func (m master) resize(tty *os.File) error {
	ttyConn, err := tty.SyscallConn()
	if err != nil {
		return err
	}
	var size *unix.Winsize
	var sizeErr error
	if err := ttyConn.Control(func(fd uintptr) {
		size, sizeErr = unix.IoctlGetWinsize(int(fd), unix.TIOCGWINSZ)
	}); err != nil {
		return err
	}
	if sizeErr != nil {
		return fmt.Errorf("read tty window size: %w", sizeErr)
	}
	conn, err := m.SyscallConn()
	if err != nil {
		return err
	}
	var ioctlErr error
	if err := conn.Control(func(fd uintptr) {
		ioctlErr = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, size)
	}); err != nil {
		return err
	}
	if ioctlErr != nil {
		return fmt.Errorf("set PTY window size: %w", ioctlErr)
	}
	return nil
}

// WithRelay passes the task its complete standard I/O, substituting the slave
// for terminal-backed streams. It closes the slave when the task returns.
func (t Terminal) WithRelay(ctx context.Context, mode Mode, task func(context.Context, Terminal) error) (err error) {
	discovered, err := t.Get()
	if err != nil {
		return fmt.Errorf("Get(): %w", err)
	}
	tty, ok := discovered.Get()
	if !ok {
		return task(ctx, t)
	}
	forwardInput := isTerminal(t[0])
	// Input can arrive at the host tty during startup under its original
	// settings. Switching modes here leaves any unread bytes queued.
	// With redirected stdin, preserve signal handling so Ctrl+C interrupts
	// the runner instead of becoming a byte the relay discards.
	tty, restore, err := reopenTTY(tty, forwardInput)
	if err != nil {
		return fmt.Errorf("reopenTTY(tty): %w", err)
	}
	defer tty.Close()
	defer func() {
		if restoreErr := restore(); restoreErr != nil {
			err = errors.Join(err, fmt.Errorf("restore tty mode: %w", restoreErr))
		}
	}()

	master, err := openMaster()
	if err != nil {
		return fmt.Errorf("openMaster(): %w", err)
	}
	defer master.Close()

	return scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		// Resize forwarding task
		changes := make(chan os.Signal, 1)
		signal.Notify(changes, syscall.SIGWINCH)
		// Set the initial size before opening the slave for the child.
		if err := master.resize(tty); err != nil {
			signal.Stop(changes)
			return err
		}
		s.SpawnBg(func() error {
			defer signal.Stop(changes)
			for {
				if _, err := utils.Recv(ctx, changes); err != nil {
					return nil
				}
				if err := master.resize(tty); err != nil {
					if errors.Is(err, os.ErrClosed) {
						return nil
					}
					return err
				}
			}
		})

		slave, err := master.openSlave(mode)
		if err != nil {
			return fmt.Errorf("openSlave(): %w", err)
		}
		defer slave.Close()
		s.SpawnBg(func() error { return utils.IgnoreCancel(master.copyRelay(ctx, tty, forwardInput)) })
		streams := t
		for slot, file := range t {
			if isTerminal(file) {
				streams[slot] = slave
			}
		}
		return task(ctx, streams)
	})
}

func (m master) copyRelay(ctx context.Context, tty *os.File, forwardInput bool) error {
	ignoreClosed := func(_ int64, err error) error {
		// Linux can report a PTY hangup as EIO on either read or write.
		if errors.Is(err, os.ErrClosed) || errors.Is(err, unix.EIO) {
			return nil
		}
		return err
	}
	return scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		input := io.Discard
		if forwardInput {
			input = m
		}
		s.SpawnBg(func() error { return ignoreClosed(io.Copy(input, tty)) })
		s.SpawnBg(func() error { return ignoreClosed(io.Copy(tty, m)) })
		<-ctx.Done()
		s.Cancel(ctx.Err())
		_ = m.Close()
		_ = tty.Close()
		return nil
	})
}

type master struct{ *os.File }

func (m master) openSlave(mode Mode) (_ *os.File, err error) {
	conn, err := m.SyscallConn()
	if err != nil {
		return nil, err
	}
	var slave *os.File
	var openErr error
	if err := conn.Control(func(fd uintptr) {
		if err := unix.IoctlSetPointerInt(int(fd), unix.TIOCSPTLCK, 0); err != nil {
			openErr = os.NewSyscallError("TIOCSPTLCK", err)
			return
		}
		// TIOCGPTPEER opens the slave paired with this master without a path lookup.
		peer, _, errno := unix.Syscall(unix.SYS_IOCTL, fd, unix.TIOCGPTPEER, unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC)
		if errno != 0 {
			openErr = os.NewSyscallError("TIOCGPTPEER", errno)
			return
		}
		slave = os.NewFile(peer, "pty slave")
	}); err != nil {
		return nil, err
	}
	if openErr != nil {
		return nil, openErr
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, slave.Close())
		}
	}()
	fd := int(slave.Fd())
	settings, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		return nil, os.NewSyscallError("TCGETS", err)
	}
	if mode == TransportMode {
		// Configure the transport slave before init uses it for preflight
		// output. Init checks raw input mode again when it starts its relay.
		rawTerminalInput(settings)
		settings.Oflag &^= unix.OPOST
	} else {
		// The host terminal handles newline conversion.
		settings.Oflag &^= unix.ONLCR
	}
	if err := unix.IoctlSetTermios(fd, unix.TCSETS, settings); err != nil {
		return nil, os.NewSyscallError("TCSETS", err)
	}
	return slave, nil
}

// reopenTTY opens an independent relay handle. The restore function uses the
// original descriptor, which remains open after the relay handle closes.
func reopenTTY(file *os.File, rawInput bool) (*os.File, func() error, error) {
	conn, err := file.SyscallConn()
	if err != nil {
		return nil, nil, err
	}
	var owned *os.File
	var openErr error
	if err := conn.Control(func(fd uintptr) {
		owned, openErr = os.OpenFile(fmt.Sprintf("/proc/self/fd/%d", fd), os.O_RDWR|unix.O_NONBLOCK|unix.O_NOCTTY, 0)
	}); err != nil {
		return nil, nil, err
	}
	if openErr != nil {
		return nil, nil, openErr
	}
	if !rawInput {
		return owned, func() error { return nil }, nil
	}
	restore, err := enableRawInput(file)
	if err != nil {
		return nil, nil, errors.Join(fmt.Errorf("enableRawInput(tty): %w", err), owned.Close())
	}
	return owned, restore, nil
}
