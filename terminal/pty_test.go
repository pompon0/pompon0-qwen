package terminal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/pompon0/pompon0-qwen/utils"
	"golang.org/x/sys/unix"
)

func TestTerminalGetAcceptsUnalignedFDs(t *testing.T) {
	_, slave := relayTestPTY(t)
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	discovered, err := (Terminal{null, slave, null}).Get()
	if file, ok := discovered.Get(); err != nil || !ok || file != slave {
		t.Fatalf("Get() = %v, %v, want the terminal in stdout", discovered, err)
	}
}

func TestTerminalGetValidatesEveryStream(t *testing.T) {
	_, first := relayTestPTY(t)
	_, second := relayTestPTY(t)
	unsupported, err := os.Open("/dev/zero")
	if err != nil {
		t.Fatal(err)
	}
	defer unsupported.Close()
	for _, test := range []struct {
		streams Terminal
		wantErr string
	}{
		{Terminal{first, first, unsupported}, "VerifyStream(stdio slot 2)"},
		{Terminal{first, first, second}, "standard streams refer to different terminals"},
	} {
		if file, err := test.streams.Get(); file.IsPresent() || err == nil || !strings.Contains(err.Error(), test.wantErr) {
			t.Errorf("Get() = %v, %v, want %q", file, err, test.wantErr)
		}
	}
}

func TestPTYRelayValidationFailureDoesNotRunTask(t *testing.T) {
	upstream, err := os.Open("/dev/zero")
	if err != nil {
		t.Fatal(err)
	}
	defer upstream.Close()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	err = (Terminal{upstream, upstream, upstream}).WithRelay(ctx, WorkloadMode, func(context.Context, Terminal) error {
		t.Error("ran task after PTY setup failed")
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "unsupported descriptor type") {
		t.Fatalf("relay setup error = %v, want descriptor rejection", err)
	}
}

func TestPTYRelayCancellation(t *testing.T) {
	_, slave := relayTestPTY(t)
	wantSize := unix.Winsize{Row: 31, Col: 97}
	if err := unix.IoctlSetWinsize(int(slave.Fd()), unix.TIOCSWINSZ, &wantSize); err != nil {
		t.Fatal(err)
	}
	flags, err := unix.FcntlInt(slave.Fd(), unix.F_GETFL, 0)
	if err != nil {
		t.Fatal(err)
	}
	mode, err := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	var opened utils.Option[*os.File]
	err = (Terminal{slave, slave, slave}).WithRelay(ctx, WorkloadMode, func(ctx context.Context, files Terminal) error {
		downstream := files[0]
		opened = utils.Some(downstream)
		if flags, err := unix.FcntlInt(downstream.Fd(), unix.F_GETFD, 0); err != nil || flags&unix.FD_CLOEXEC == 0 {
			return fmt.Errorf("slave descriptor flags = %d, %v, want close-on-exec", flags, err)
		}
		if size, err := unix.IoctlGetWinsize(int(downstream.Fd()), unix.TIOCGWINSZ); err != nil || *size != wantSize {
			return fmt.Errorf("initial PTY window size = %v, %v, want %v", size, err, wantSize)
		}
		cancel()
		return nil
	})
	if err != nil {
		t.Fatalf("relay after cancellation = %v, want success", err)
	}
	downstream, present := opened.Get()
	if !present {
		t.Fatal("relay never opened the slave")
	}
	if _, err := downstream.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("slave FD after closing relay: %v, want file closed", err)
	}
	if got, err := unix.FcntlInt(slave.Fd(), unix.F_GETFL, 0); err != nil || got != flags {
		t.Fatalf("upstream descriptor flags = %d, %v, want %d", got, err, flags)
	}
	if got, err := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS); err != nil || *got != *mode {
		t.Fatalf("upstream terminal mode after cancellation = %v, %v, want %v", got, err, mode)
	}
}

func TestPTYRelayDropsInputAndForwardsOutput(t *testing.T) {
	t.Run("transport", func(t *testing.T) { testPTYRelayDropsInputAndForwardsOutput(t, TransportMode) })
	t.Run("workload", func(t *testing.T) { testPTYRelayDropsInputAndForwardsOutput(t, WorkloadMode) })
}

func testPTYRelayDropsInputAndForwardsOutput(t *testing.T, relayMode Mode) {
	t.Helper()
	upstream, slave := relayTestPTY(t)
	output, err := os.OpenFile(slave.Name(), os.O_WRONLY|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	fd := int(slave.Fd())
	mode, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		t.Fatal(err)
	}
	mode.Lflag &^= unix.ECHO | unix.ECHONL
	if err := unix.IoctlSetTermios(fd, unix.TCSETS, mode); err != nil {
		t.Fatal(err)
	}
	if _, err := upstream.WriteString("queued line\nunfinished line"); err != nil {
		t.Fatal(err)
	}
	poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	if ready, err := unix.Poll(poll, 1000); err != nil || ready != 1 || poll[0].Revents != unix.POLLIN {
		t.Fatalf("queued terminal input was not readable: %v, %v", poll, err)
	}
	const message = "terminal output"
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	input, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	if err := (Terminal{input, output, output}).WithRelay(ctx, relayMode, func(ctx context.Context, files Terminal) error {
		downstream := files[1]
		for {
			ready, err := unix.Poll(poll, 0)
			if err != nil {
				return err
			}
			if ready == 0 {
				break
			}
			if err := utils.Sleep(ctx, time.Millisecond); err != nil {
				return fmt.Errorf("waiting for relay to discard queued input: %w", err)
			}
		}
		if _, err := downstream.WriteString(message); err != nil {
			return err
		}
		if err := upstream.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
			return err
		}
		got := make([]byte, len(message))
		if _, err := io.ReadFull(upstream, got); err != nil || string(got) != message {
			return fmt.Errorf("terminal output = %q, %v, want %q", got, err, message)
		}
		if err := downstream.Close(); err != nil {
			return err
		}
		// The output task may hit EIO now, but that must leave the scope active.
		return utils.Sleep(ctx, 10*time.Millisecond)
	}); err != nil {
		t.Fatal(err)
	}
	// A partial line was never readable by the relay. Verify it was not flushed.
	rawTerminalInput(mode)
	if err := unix.IoctlSetTermios(fd, unix.TCSETS, mode); err != nil {
		t.Fatal(err)
	}
	if ready, err := unix.Poll(poll, 0); err != nil || ready != 1 || poll[0].Revents != unix.POLLIN {
		t.Fatalf("partial line was discarded: %v, %v", poll, err)
	}
}

func TestPTYRelayIgnoresWriteAfterUpstreamHangup(t *testing.T) {
	upstream, slave := relayTestPTY(t)
	input, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	err = (Terminal{input, slave, slave}).WithRelay(ctx, TransportMode, func(ctx context.Context, files Terminal) error {
		if err := upstream.Close(); err != nil {
			return err
		}
		if _, err := slave.WriteString("verify hangup"); !errors.Is(err, unix.EIO) {
			return fmt.Errorf("write to hung-up slave = %v, want EIO", err)
		}
		if _, err := files[1].WriteString("relay output"); err != nil {
			return err
		}
		return utils.Sleep(ctx, 10*time.Millisecond)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func relayTestPTY(t *testing.T) (master, slave *os.File) {
	t.Helper()
	master, err := os.OpenFile("/dev/pts/ptmx", os.O_RDWR|unix.O_NONBLOCK|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = master.Close() })
	fd := int(master.Fd())
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	number, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	slave, err = os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = slave.Close() })
	return master, slave
}
