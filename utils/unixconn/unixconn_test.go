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

type concurrentAPI struct{}
type streamAPI struct{}
type errorAPI struct{}
type testReq struct{}
type testResp struct{}

var concurrentMethod = Register[concurrentAPI, int, int]("echo")
var streamMethod = Register[streamAPI, string, string]("echo")
var errorMethod = Register[errorAPI, testReq, testResp]("reject")

func runTestServer[API any](ctx context.Context, path utils.AbsPath, call func(context.Context, ServerAddr[API]) error, handlers ...MethodHandler[API]) error {
	return WithServer(utils.Some(path), func(server *Server[API]) error {
		return scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
			s.SpawnBg(func() error { return server.Run(ctx, handlers...) })
			return call(ctx, server.Addr())
		})
	})
}

func TestRunServerHandlesConcurrentRequests(t *testing.T) {
	path := utils.AbsPath(t.TempDir()).Join("rpc.sock")
	firstStarted, secondStarted := make(chan struct{}), make(chan struct{})
	handler := concurrentMethod.Handler(func(ctx context.Context, _ Peer, request int, _ []*os.File) (int, []*os.File, error) {
		if request == 1 {
			close(firstStarted)
			_, _, err := utils.RecvOrClosed(ctx, secondStarted)
			return request, nil, err
		}
		close(secondStarted)
		return request, nil, nil
	})
	call := func(ctx context.Context, addr ServerAddr[concurrentAPI], request int) error {
		reply, files, err := concurrentMethod.Call(ctx, addr, request, nil)
		defer closeFiles(files)
		if err != nil {
			return err
		}
		if reply != request || len(files) != 0 {
			return fmt.Errorf("call %d returned %d and %d files", request, reply, len(files))
		}
		return nil
	}
	err := utils.WithTimeout(t.Context(), 5*time.Second, func(ctx context.Context) error {
		return runTestServer(ctx, path, func(ctx context.Context, addr ServerAddr[concurrentAPI]) error {
			return scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
				s.Spawn(func() error { return call(ctx, addr, 1) })
				if _, _, err := utils.RecvOrClosed(ctx, firstStarted); err != nil {
					return err
				}
				return call(ctx, addr, 2)
			})
		}, handler)
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := path.Lstat(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket path remains after shutdown: %v", err)
	}
}

func TestServerRequiresOneHandlerPerMethod(t *testing.T) {
	handler := concurrentMethod.Handler(func(_ context.Context, _ Peer, n int, _ []*os.File) (int, []*os.File, error) {
		return n, nil, nil
	})
	err := WithServer(utils.None[utils.AbsPath](), func(server *Server[concurrentAPI]) error {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := server.Run(ctx); err == nil || !strings.Contains(err.Error(), "missing handler") {
			return fmt.Errorf("Run with a missing handler: %v", err)
		}
		if err := server.Run(ctx, handler, handler); err == nil || !strings.Contains(err.Error(), "duplicate handler") {
			return fmt.Errorf("Run with a duplicate handler: %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestWithServerFromFDRejectsInvalidListeners(t *testing.T) {
	check := func(fd int) {
		t.Helper()
		err := WithServerFromFD(fd, func(*Server[concurrentAPI]) error {
			t.Fatalf("WithServerFromFD called the callback for invalid FD %d", fd)
			return nil
		})
		if err == nil {
			t.Fatalf("WithServerFromFD accepted invalid FD %d", fd)
		}
		if _, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); !errors.Is(err, unix.EBADF) {
			t.Fatalf("WithServerFromFD did not close rejected FD %d: %v", fd, err)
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
	input, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	message := strings.Repeat("JSON over a Unix stream. ", 32_768)
	handler := streamMethod.Handler(func(_ context.Context, _ Peer, request string, files []*os.File) (string, []*os.File, error) {
		if len(files) != 1 || request != message {
			return "", nil, fmt.Errorf("received %d bytes and %d files", len(request), len(files))
		}
		if _, err := files[0].Stat(); err != nil {
			return "", nil, err
		}
		file, err := os.Open(os.DevNull)
		if err != nil {
			return "", nil, err
		}
		return request, []*os.File{file}, nil
	})
	err = utils.WithTimeout(t.Context(), 5*time.Second, func(ctx context.Context) error {
		return runTestServer(ctx, path, func(ctx context.Context, _ ServerAddr[streamAPI]) error {
			response, files, err := streamMethod.Call(ctx, PathAddr[streamAPI](path), message, []*os.File{input})
			defer closeFiles(files)
			if err != nil {
				return err
			}
			if response != message || len(files) != 1 {
				return fmt.Errorf("reply contained %d bytes and %d files", len(response), len(files))
			}
			_, err = files[0].Stat()
			return err
		}, handler)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestServerReturnsHandlerErrorToClient(t *testing.T) {
	path := utils.AbsPath(t.TempDir()).Join("rpc.sock")
	handlerErr := errors.New("request rejected")
	handler := errorMethod.Handler(func(context.Context, Peer, testReq, []*os.File) (testResp, []*os.File, error) {
		return testResp{}, nil, handlerErr
	})
	err := runTestServer(t.Context(), path, func(ctx context.Context, addr ServerAddr[errorAPI]) error {
		_, files, err := errorMethod.Call(ctx, addr, testReq{}, nil)
		defer closeFiles(files)
		if err == nil || err.Error() != handlerErr.Error() || len(files) != 0 {
			return fmt.Errorf("client received %v and %d files, want only %v", err, len(files), handlerErr)
		}
		return nil
	}, handler)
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
		callCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		callDone := make(chan struct{})
		defer close(callDone)
		s.Spawn(func() error {
			conn, err := listener.AcceptUnix()
			if err != nil {
				return err
			}
			defer conn.Close()
			_, files, err := receive[request[testReq]](conn)
			closeFiles(files)
			cancel()
			if err != nil {
				return err
			}
			_, _, err = utils.RecvOrClosed(ctx, callDone)
			return err
		})
		_, files, err := errorMethod.Call(callCtx, PathAddr[errorAPI](path), testReq{}, nil)
		defer closeFiles(files)
		if !errors.Is(err, context.Canceled) {
			return fmt.Errorf("Call returned %v, want context.Canceled", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
