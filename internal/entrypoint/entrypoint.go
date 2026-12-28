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
	"fmt"
	"log"
	"net/url"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"strings"

	"github.com/pompon0/pompon0-qwen/internal/process"
	"golang.org/x/sys/unix"
)

const Environment = "QWEN_BOX_MODE"
const socketFD = 3

// Name is the import path of the package that owns a handler.
type Name string

type registration struct {
	origin string
	run    func(context.Context) (int, error)
}

var handlers = make(map[Name]registration)

func register(name Name, origin string, handler func(context.Context) (int, error)) {
	if _, exists := handlers[name]; exists {
		panic(fmt.Sprintf("duplicate entry point %q", name))
	}
	handlers[name] = registration{origin: origin, run: handler}
}

// Response contains the JSON value to send and the child's exit code.
type Response[T any] struct {
	JSON     T
	ExitCode int
}

// Handler receives the decoded request and its files and returns a response
// and files to send back.
type Handler[T, R any] = func(context.Context, T, []*os.File) (Response[R], []*os.File, error)

// Runner starts the child with the call's socket and waits for it to exit.
type Runner = func(context.Context, Call) error

// Entrypoint can be called directly to launch through a custom runner, such as
// crun. Use Run for ordinary self-exec. Both wait for the child to exit and
// return its JSON response and files on success. The caller retains its input
// files and takes ownership of returned files.
type Entrypoint[T, R any] func(context.Context, T, []*os.File, Runner) (R, []*os.File, error)

// Run re-executes the current binary, applying any command configuration
// before starting the child.
func (entry Entrypoint[T, R]) Run(ctx context.Context, request T, files []*os.File, configure ...func(*exec.Cmd)) (R, []*os.File, error) {
	return entry(ctx, request, files, func(ctx context.Context, call Call) error {
		cmd := call.command(ctx)
		for _, apply := range configure {
			apply(cmd)
		}
		return cmd.Run()
	})
}

// Register registers a named package-level handler for JSON requests and
// replies over FD 3. The handler borrows its input files and transfers
// ownership of its returned files to the dispatcher.
// The package's import path is the dispatch key, and the function name is the
// log origin.
func Register[T, R any](handler Handler[T, R]) Entrypoint[T, R] {
	name, origin := identify(handler)
	register(name, origin, func(ctx context.Context) (int, error) {
		socket := os.NewFile(socketFD, "entry point socket")
		defer socket.Close()
		request, files, err := receive[T](socket)
		if err != nil {
			return 0, err
		}
		defer CloseFiles(files)
		response, replyFiles, err := handler(ctx, request, files)
		defer CloseFiles(replyFiles)
		if err != nil {
			return 0, err
		}
		if err := send(socket, response.JSON, replyFiles); err != nil {
			return 0, err
		}
		return response.ExitCode, nil
	})
	return func(ctx context.Context, request T, files []*os.File, run Runner) (R, []*os.File, error) {
		var zero R
		pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			return zero, nil, fmt.Errorf("Socketpair(entry point): %w", err)
		}
		parent := os.NewFile(uintptr(pair[0]), "entry point caller")
		defer parent.Close()
		child := os.NewFile(uintptr(pair[1]), "entry point child")
		defer child.Close()
		if err := send(parent, request, files); err != nil {
			return zero, nil, err
		}
		if err := run(ctx, Call{name: name, socket: child}); err != nil {
			return zero, nil, err
		}
		return receive[R](parent)
	}
}

func identify(handler any) (Name, string) {
	function := runtime.FuncForPC(reflect.ValueOf(handler).Pointer())
	if function == nil {
		panic("entry point requires a named package-level function")
	}
	symbol := function.Name()
	start := strings.LastIndexByte(symbol, '/') + 1
	pkg, origin, ok := strings.Cut(symbol[start:], ".")
	if !ok || origin == "" || strings.ContainsAny(origin, ".[]-") {
		panic(fmt.Sprintf("entry point %q must be a named package-level function", symbol))
	}
	// Linker symbols escape dots in the last component of an import path.
	path, err := url.PathUnescape(symbol[:start] + pkg)
	if err != nil {
		panic(fmt.Sprintf("decode entry point package %q: %v", symbol, err))
	}
	return Name(path), origin
}

// Call supplies the inherited descriptors and environment for a runner.
type Call struct {
	name   Name
	socket *os.File
}

// Files returns the socket descriptor to pass on FD 3.
func (call Call) Files() []*os.File { return []*os.File{call.socket} }

// Environment selects this entry point when another runtime starts the binary.
func (call Call) Environment() map[string]string {
	return map[string]string{Environment: string(call.name)}
}

// command re-executes the current binary with the invocation socket on FD 3.
func (call Call) command(ctx context.Context) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "/proc/self/exe")
	cmd.Env = append(cmd.Environ(), Environment+"="+string(call.name))
	cmd.ExtraFiles = call.Files()
	return cmd
}

// Run handles an internal invocation when QWEN_BOX_MODE is set. It returns the
// exit status and whether it handled the invocation. It clears the selector
// before dispatch so the selector cannot leak to children.
func Run() (status int, handled bool) {
	mode, ok := os.LookupEnv(Environment)
	if !ok {
		return 0, false
	}
	status, err := run(context.Background(), Name(mode))
	if err != nil {
		log.Printf("%v", err)
		if code, ok := process.ExitCode(err); ok {
			return code, true
		}
		return 1, true
	}
	return status, true
}

func run(ctx context.Context, name Name) (int, error) {
	if err := os.Unsetenv(Environment); err != nil {
		return 0, fmt.Errorf("Unsetenv(%s): %w", Environment, err)
	}
	handler, ok := handlers[name]
	if !ok {
		return 0, fmt.Errorf("unknown entry point %q", name)
	}
	log.SetPrefix("origin=" + handler.origin + " ")
	if len(os.Args) > 1 {
		return 0, fmt.Errorf("entry point %q takes a request on FD %d", name, socketFD)
	}
	if err := process.MarkInheritedFilesCloseOnExec(); err != nil {
		return 0, err
	}
	return handler.run(ctx)
}
