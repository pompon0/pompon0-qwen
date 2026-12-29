package unixconn

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/scope"
	"golang.org/x/sys/unix"
)

func TestRunServerHandlesConcurrentRequests(t *testing.T) {
	path := utils.AbsPath(t.TempDir()).Join("rpc.sock")
	listener, err := Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	firstStarted, secondStarted := make(chan struct{}), make(chan struct{})
	handle := func(ctx context.Context, request Request[int]) (int, []*os.File, error) {
		if request.Value == 1 {
			close(firstStarted)
			_, _, err := utils.RecvOrClosed(ctx, secondStarted)
			return request.Value, nil, err
		}
		close(secondStarted)
		return request.Value, nil, nil
	}
	call := func(ctx context.Context, request int) error {
		reply, files, err := PathAddr(path).Call[int, int](ctx, request, nil)
		defer closeFiles(files)
		if err != nil {
			return err
		}
		if reply != request || len(files) != 0 {
			return fmt.Errorf("call %d returned %d and %d files", request, reply, len(files))
		}
		return nil
	}
	err = utils.WithTimeout(t.Context(), 5*time.Second, func(ctx context.Context) error {
		return scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
			s.SpawnBg(func() error { return RunServer(ctx, listener, handle) })
			s.Spawn(func() error { return call(ctx, 1) })
			if _, _, err := utils.RecvOrClosed(ctx, firstStarted); err != nil {
				return err
			}
			return call(ctx, 2)
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = PathAddr(path).Call[int, int](t.Context(), 1, nil)
	if !errors.Is(err, unix.ECONNREFUSED) {
		t.Fatalf("connection after shutdown returned %v, want ECONNREFUSED", err)
	}
}

type testReq struct{}
type testResp struct{}

func TestRunServerRejectsInvalidListeners(t *testing.T) {
	check := func(fd int) {
		t.Helper()
		file := os.NewFile(uintptr(fd), "invalid listener")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		cancel()
		err := RunServer(ctx, file, func(context.Context, Request[testReq]) (testResp, []*os.File, error) {
			return testResp{}, nil, nil
		})
		if err == nil {
			t.Fatalf("RunServer accepted invalid FD %d", fd)
		}
		if _, err := file.Stat(); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("RunServer did not close rejected FD %d: %v", fd, err)
		}
	}

	path := utils.AbsPath(t.TempDir()).Join("ordinary-file")
	fd, err := unix.Open(path.String(), unix.O_CREAT|unix.O_RDONLY|unix.O_CLOEXEC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	check(fd)

	fd, err = unix.Socket(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	check(fd)

	stream, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(stream[0])
	check(stream[1])
}

func TestRunServerStreamsLargeJSONWithFiles(t *testing.T) {
	path := utils.AbsPath(t.TempDir()).Join("rpc.sock")
	listener, err := Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	input, err := os.Open(os.DevNull)
	if err != nil {
		listener.Close()
		t.Fatal(err)
	}
	defer input.Close()
	message := strings.Repeat("JSON over a Unix stream. ", 32_768)
	handle := func(_ context.Context, request Request[string]) (string, []*os.File, error) {
		if len(request.Files) != 1 || request.Value != message {
			return "", nil, fmt.Errorf("received %d bytes and %d files", len(request.Value), len(request.Files))
		}
		if _, err := request.Files[0].Stat(); err != nil {
			return "", nil, err
		}
		file, err := os.Open(os.DevNull)
		if err != nil {
			return "", nil, err
		}
		return request.Value, []*os.File{file}, nil
	}
	err = utils.WithTimeout(t.Context(), 5*time.Second, func(ctx context.Context) error {
		return scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
			s.SpawnBg(func() error { return RunServer(ctx, listener, handle) })
			response, files, err := PathAddr(path).Call[string, string](ctx, message, []*os.File{input})
			defer closeFiles(files)
			if err != nil {
				return err
			}
			if response != message || len(files) != 1 {
				return fmt.Errorf("reply contained %d bytes and %d files", len(response), len(files))
			}
			_, err = files[0].Stat()
			return err
		})
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestServerReturnsHandlerErrorToClient(t *testing.T) {
	path := utils.AbsPath(t.TempDir()).Join("rpc.sock")
	listener, err := Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	handlerErr := errors.New("request rejected")
	handle := func(context.Context, Request[testReq]) (testResp, []*os.File, error) {
		return testResp{}, nil, handlerErr
	}
	err = scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error { return RunServer(ctx, listener, handle) })
		_, files, err := PathAddr(path).Call[testReq, testResp](ctx, testReq{}, nil)
		defer closeFiles(files)
		if err == nil || err.Error() != handlerErr.Error() || len(files) != 0 {
			t.Errorf("client received %v and %d files, want only %v", err, len(files), handlerErr)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestCallCancellationInterruptsReplyWait(t *testing.T) {
	path := utils.AbsPath(t.TempDir()).Join("rpc.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path.String(), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	err = scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		s.Spawn(func() error {
			defer cancel()
			conn, err := listener.AcceptUnix()
			if err != nil {
				return err
			}
			defer conn.Close()
			return withConn(ctx, conn, func(context.Context) error {
				_, files, err := receive[testReq](conn)
				closeFiles(files)
				return err
			})
		})
		_, files, err := PathAddr(path).Call[testReq, testResp](ctx, testReq{}, nil)
		defer closeFiles(files)
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Call returned %v, want context.Canceled", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
