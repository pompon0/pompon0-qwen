// Package entrypoint dispatches re-executed qwen-box processes.
//
// The launcher and mount worker execute /proc/self/exe. Container init executes
// a read-only bind mount of the same file. On Linux, these processes can share
// physical pages for code and file-backed read-only data through the page
// cache. Each process has its own Go heap, stacks, and writable runtime state.
// To measure their combined resident memory, sum PSS from
// /proc/<pid>/smaps_rollup. RSS counts shared pages for every process using them.
package entrypoint

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"reflect"
	"strconv"
	"sync"
	"syscall"

	"github.com/pompon0/pompon0-qwen/internal/process"
	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/scope"
	"github.com/pompon0/pompon0-qwen/utils/unixconn"
)

const (
	endpointEnvVar = "QWEN_BOX_SOCKET_FD"
	listenerFD     = 3
)

// Name is the handler type's package import path and name.
type Name string

type invocationReply[R any] struct {
	Response R
	Error    string
	ExitCode int
}

type api struct{}

// Addr identifies the entrypoint server in a running child.
type Addr = unixconn.ServerAddr[api]

var handlers []unixconn.MethodHandler[api]
var setOrigin sync.Once

// ErrChildShutdown is the runner's cancellation cause after the caller
// finishes making requests.
var ErrChildShutdown = errors.New("entry point requests finished")

// HandlerError reports an error already logged by the child.
type HandlerError struct {
	message string
	code    int
}

func (err HandlerError) Error() string { return err.message }
func (err HandlerError) ExitCode() int { return err.code }

type Handler[T, R any] interface {
	// Handle receives the decoded request and its files and returns a response
	// and files to send back.
	Handle(context.Context, T, []*os.File) (R, []*os.File, error)
}

// Runner starts the child with the call's socket and waits for it. It must
// arrange for context cancellation to send SIGTERM to the child.
type Runner = func(context.Context, Call) error

// Entrypoint identifies a typed handler in a child process.
type Entrypoint[T, R any] struct {
	method unixconn.Method[api, T, invocationReply[R]]
}

func closeFiles(files []*os.File) {
	for _, file := range files {
		file.Close()
	}
}

// WithChild starts a child that can handle concurrent calls to registered
// entrypoints. When task returns, it shuts down the listener and waits for the child.
func WithChild(ctx context.Context, run Runner, task func(context.Context, Addr) error) error {
	return unixconn.WithServer(utils.None[utils.AbsPath](), func(server *unixconn.Server[api]) error {
		listener, err := server.File()
		if err != nil {
			return err
		}
		defer listener.Close()

		var runErr error
		taskErr := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
			runCtx, stopRun := context.WithCancelCause(ctx)
			defer stopRun(ErrChildShutdown)
			s.SpawnBg(func() error {
				defer s.Cancel(nil)
				runErr = run(runCtx, Call{listener: listener})
				if runErr == context.Canceled && context.Cause(runCtx) == ErrChildShutdown {
					runErr = nil
				}
				return nil
			})
			return task(ctx, server.Addr())
		})
		if runErr != nil {
			return runErr
		}
		return taskErr
	})
}

// Call exchanges one request and reply with a running child. The caller
// retains its input files and takes ownership of the returned files.
func (entry Entrypoint[T, R]) Call(ctx context.Context, addr Addr, request T, files []*os.File) (R, []*os.File, error) {
	var zero R
	reply, output, err := entry.method.Call(ctx, addr, request, files)
	if err != nil {
		return zero, nil, err
	}
	if reply.Error != "" {
		closeFiles(output)
		return zero, nil, HandlerError{message: reply.Error, code: reply.ExitCode}
	}
	return reply.Response, output, nil
}

// Launch makes one call through a custom runner, such as crun, and waits for
// the child to exit. The caller retains input files and owns returned files.
func (entry Entrypoint[T, R]) Launch(ctx context.Context, request T, files []*os.File, run Runner) (R, []*os.File, error) {
	var response R
	var output []*os.File
	err := WithChild(ctx, run, func(ctx context.Context, addr Addr) error {
		var err error
		response, output, err = entry.Call(ctx, addr, request, files)
		return err
	})
	if err != nil {
		closeFiles(output)
		var zero R
		return zero, nil, err
	}
	return response, output, nil
}

// Run re-executes the current binary, applying any command configuration
// before starting the child.
func (entry Entrypoint[T, R]) Run(ctx context.Context, request T, files []*os.File, configure ...func(*exec.Cmd)) (R, []*os.File, error) {
	return entry.Launch(ctx, request, files, func(ctx context.Context, call Call) error {
		cmd := call.Command(ctx)
		for _, apply := range configure {
			apply(cmd)
		}
		return cmd.Run()
	})
}

// Register registers a handler for JSON requests and
// replies over a temporary Unix socket. The handler borrows its input files and transfers
// ownership of its returned files to the dispatcher.
// The handler must be a named concrete type or a pointer to one.
// The dispatch key is package-path:type-name. The first handler determines the
// child's log origin for its lifetime.
func Register[T, R any, H Handler[T, R]](handler H) Entrypoint[T, R] {
	handlerType := reflect.TypeFor[H]()
	if handlerType.Kind() == reflect.Pointer {
		handlerType = handlerType.Elem()
	}
	if handlerType.Kind() == reflect.Interface || handlerType.Name() == "" || handlerType.PkgPath() == "" {
		panic(fmt.Errorf("entry point handler %v must be a named concrete type", handlerType))
	}
	name := Name(handlerType.PkgPath() + ":" + handlerType.Name())
	method := unixconn.Register[api, T, invocationReply[R]](string(name))
	handlers = append(handlers, method.Handler(func(ctx context.Context, _ unixconn.Peer, request T, files []*os.File) (invocationReply[R], []*os.File, error) {
		setOrigin.Do(func() { log.SetPrefix("origin=" + handlerType.Name() + " ") })
		response, output, err := handler.Handle(ctx, request, files)
		if err != nil {
			closeFiles(output)
			log.Printf("%v", err)
			code, ok := process.ExitCode(err)
			if !ok {
				code = 1
			}
			return invocationReply[R]{Error: err.Error(), ExitCode: code}, nil, nil
		}
		return invocationReply[R]{Response: response}, output, nil
	}))
	return Entrypoint[T, R]{method: method}
}

// Call supplies the listener and its environment marker for a runner.
type Call struct {
	listener *os.File
}

// Files supplies the listener to inherit as FD 3.
func (call Call) Files() []*os.File { return []*os.File{call.listener} }

// Environment identifies the inherited listener when another runtime starts the binary.
func (call Call) Environment() map[string]string {
	return map[string]string{endpointEnvVar: strconv.Itoa(listenerFD)}
}

// Command re-executes the current binary with the inherited listener.
func (call Call) Command(ctx context.Context) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "/proc/self/exe")
	cmd.Env = append(cmd.Environ(), endpointEnvVar+"="+strconv.Itoa(listenerFD))
	cmd.ExtraFiles = call.Files()
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	return cmd
}

// Run handles internal invocations when QWEN_BOX_SOCKET_FD identifies the listener.
// It returns the exit status and whether it handled the invocation.
func Run(ctx context.Context) (status int, handled bool) {
	value, ok := os.LookupEnv(endpointEnvVar)
	if !ok {
		return 0, false
	}
	if err := run(ctx, value); err != nil {
		log.Printf("%v", err)
		if code, ok := process.ExitCode(err); ok {
			return code, true
		}
		return 1, true
	}
	return 0, true
}

func run(ctx context.Context, value string) error {
	if err := os.Unsetenv(endpointEnvVar); err != nil {
		return fmt.Errorf("Unsetenv(%s): %w", endpointEnvVar, err)
	}
	fd, err := strconv.ParseInt(value, 10, 32)
	if err != nil || fd < listenerFD {
		return fmt.Errorf("%s must identify a descriptor above stderr, got %q", endpointEnvVar, value)
	}
	if len(os.Args) > 1 {
		return fmt.Errorf("entry points take requests over their Unix socket")
	}
	if err := process.MarkInheritedFilesCloseOnExec(); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM)
	defer stop()
	return unixconn.WithServerFromFD(int(fd), func(server *unixconn.Server[api]) error {
		return server.Run(ctx, handlers...)
	})
}
