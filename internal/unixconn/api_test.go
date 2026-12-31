package unixconn

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/scope"
)

type testAPI struct{}

var echo = Register[testAPI, string, string]("echo")

func TestPathSocketStreamsJSONAndReportsPeer(t *testing.T) {
	path := utils.AbsPath(t.TempDir()).Join("rpc.sock")
	message := strings.Repeat("JSON over a Unix stream. ", 32_768)
	handler := echo.Handler(func(_ context.Context, peer Peer, request string, _ []*os.File) (string, []*os.File, error) {
		cred, pid, err := peer.Process()
		if err != nil {
			return "", nil, err
		}
		defer pid.Close()
		if cred.Pid != int32(os.Getpid()) || cred.Uid != uint32(os.Geteuid()) {
			return "", nil, fmt.Errorf("unexpected peer credentials: %v", cred)
		}
		if exited, err := pid.Exited(); err != nil || exited {
			return "", nil, fmt.Errorf("Exited for live peer returned %t, %v", exited, err)
		}
		return request, nil, nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err := WithServer(utils.Some(path), func(server *Server[testAPI]) error {
		return scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
			s.SpawnBg(func() error { return utils.IgnoreCancel(server.Run(ctx, handler)) })
			response, files, err := echo.Call(ctx, PathAddr[testAPI](path), message, nil)
			defer closeFiles(files)
			if err != nil {
				return err
			}
			if response != message || len(files) != 0 {
				return fmt.Errorf("echo returned %d bytes and %d files", len(response), len(files))
			}
			return nil
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := path.Lstat(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket path remains after shutdown: %v", err)
	}
}

func TestCallCancellationInterruptsReplyWait(t *testing.T) {
	started := make(chan struct{})
	handler := echo.Handler(func(ctx context.Context, _ Peer, _ string, _ []*os.File) (string, []*os.File, error) {
		close(started)
		<-ctx.Done()
		return "", nil, ctx.Err()
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err := WithServer(utils.None[utils.AbsPath](), func(server *Server[testAPI]) error {
		return scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
			s.SpawnBg(func() error { return utils.IgnoreCancel(server.Run(ctx, handler)) })
			callCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			s.Spawn(func() error {
				if _, _, err := utils.RecvOrClosed(ctx, started); err != nil {
					return err
				}
				cancel()
				return nil
			})
			_, files, err := echo.Call(callCtx, server.Addr(), "pending", nil)
			defer closeFiles(files)
			if !errors.Is(err, context.Canceled) {
				return fmt.Errorf("Call returned %v, want context.Canceled", err)
			}
			return nil
		})
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestServerRunLeavesListenerOpenAfterCanceledAccept(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	handler := echo.Handler(func(_ context.Context, _ Peer, request string, _ []*os.File) (string, []*os.File, error) {
		return request, nil, nil
	})
	err := WithServer(utils.None[utils.AbsPath](), func(server *Server[testAPI]) error {
		if err := server.Run(ctx, handler); !errors.Is(err, context.Canceled) {
			return fmt.Errorf("Server.Run returned %v, want a canceled accept", err)
		}
		file, err := server.File()
		if err != nil {
			return err
		}
		return file.Close()
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestHandlerErrorIsOnlySentToPeer(t *testing.T) {
	handlerErr := errors.New("request rejected")
	handler := echo.Handler(func(context.Context, Peer, string, []*os.File) (string, []*os.File, error) {
		return "", nil, handlerErr
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err := WithServer(utils.None[utils.AbsPath](), func(server *Server[testAPI]) error {
		return scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
			s.Spawn(func() error {
				conn, err := server.l.Accept(ctx)
				if err != nil {
					return err
				}
				defer conn.Close()
				return serve(ctx, conn, utils.None[uint32](), map[string]MethodHandler[testAPI]{handler.method: handler})
			})
			_, files, err := echo.Call(ctx, server.Addr(), "request", nil)
			defer closeFiles(files)
			if err == nil || err.Error() != handlerErr.Error() {
				return fmt.Errorf("Call returned %v, want %q", err, handlerErr)
			}
			return nil
		})
	})
	if err != nil {
		t.Fatal(err)
	}
}
