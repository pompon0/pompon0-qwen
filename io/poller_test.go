package io

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/scope"
	"golang.org/x/sys/unix"
)

func TestCloseWakesSocketRead(t *testing.T) {
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(pair[1])
	file, err := newFile(pair[0])
	if err != nil {
		t.Fatal(err)
	}
	defer file.close()

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		attempts := make(chan struct{}, 1)
		reader := scope.Spawn1(s, func() (error, error) {
			var buffer [1]byte
			err := file.operate(ctx, &file.readDirection, func(fd int) error {
				_, err := unix.Read(fd, buffer[:])
				_ = utils.SendOrDrop(attempts, struct{}{})
				return err
			})
			return err, nil
		})
		if _, err := utils.Recv(ctx, attempts); err != nil {
			return fmt.Errorf("wait for read attempt: %w", err)
		}
		file.close()
		err, joinErr := reader.Join(ctx)
		if joinErr != nil {
			return joinErr
		}
		if !errors.Is(err, os.ErrClosed) {
			return fmt.Errorf("read returned %v, want os.ErrClosed", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestStaleEventOnlyRetriesReadOnReusedDescriptor(t *testing.T) {
	var first, second [2]int
	if err := unix.Pipe2(first[:], unix.O_CLOEXEC); err != nil {
		t.Fatal(err)
	}
	defer unix.Close(first[1])
	original, err := newFile(first[0])
	if err != nil {
		t.Fatal(err)
	}
	defer original.close()
	if err := unix.Pipe2(second[:], unix.O_CLOEXEC); err != nil {
		t.Fatal(err)
	}
	defer unix.Close(second[0])
	defer unix.Close(second[1])

	// Capture an actual event before closing the original file, as if the
	// dispatcher were delayed between EpollWait and event delivery.
	epollFD, err := unix.EpollCreate1(unix.EPOLL_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(epollFD)
	event := unix.EpollEvent{
		Events: unix.EPOLLIN,
		Fd:     int32(first[0]),
	}
	if err := unix.EpollCtl(epollFD, unix.EPOLL_CTL_ADD, first[0], &event); err != nil {
		t.Fatal(err)
	}
	if _, err := unix.Write(first[1], []byte{1}); err != nil {
		t.Fatal(err)
	}
	var queued [1]unix.EpollEvent
	for {
		n, err := unix.EpollWait(epollFD, queued[:], 1000)
		if err == unix.EINTR {
			continue
		}
		if n != 1 || err != nil {
			t.Fatalf("EpollWait returned %d events, %v", n, err)
		}
		break
	}
	slot, ok := global.pages.Load().slot(int(queued[0].Fd)).Get()
	if !ok || slot.Load() != original {
		t.Fatalf("event FD %d does not resolve to the original entry", queued[0].Fd)
	}
	// Leave a notification buffered when closing the original file.
	original.notify(queued[0].Events)
	original.close()
	// A notification for a file already loaded by the dispatcher is safe too.
	original.notify(queued[0].Events)
	descriptor, err := unix.FcntlInt(uintptr(second[0]), unix.F_DUPFD_CLOEXEC, first[0])
	if err != nil {
		t.Fatal(err)
	}
	if descriptor != first[0] {
		unix.Close(descriptor)
		t.Skip("another file acquired the original descriptor number")
	}
	reused, err := newFile(descriptor)
	if err != nil {
		t.Fatal(err)
	}
	defer reused.close()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	var data [1]byte
	if _, err := original.read(ctx, data[:], true); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("read from old handle returned %v, want os.ErrClosed", err)
	}
	original.close()
	if err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		attempts := make(chan struct{}, 2)
		reader := scope.Spawn1(s, func() (byte, error) {
			var data [1]byte
			err := reused.operate(ctx, &reused.readDirection, func(descriptor int) error {
				_, err := unix.Read(descriptor, data[:])
				if err == unix.EAGAIN {
					_ = utils.SendOrDrop(attempts, struct{}{})
				}
				return err
			})
			return data[0], err
		})
		if _, err := utils.Recv(ctx, attempts); err != nil {
			return fmt.Errorf("wait for initial EAGAIN: %w", err)
		}
		if slot.Load() != reused {
			return fmt.Errorf("event FD %d does not resolve to the reused entry", queued[0].Fd)
		}
		reused.notify(queued[0].Events)
		if _, err := utils.Recv(ctx, attempts); err != nil {
			return fmt.Errorf("wait for EAGAIN after stale notification: %w", err)
		}
		if _, err := unix.Write(second[1], []byte{2}); err != nil {
			return err
		}
		data, err := reader.Join(ctx)
		if err != nil {
			return err
		}
		if data != 2 {
			return fmt.Errorf("read returned %d, want 2", data)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
