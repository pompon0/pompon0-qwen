package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/pompon0/pompon0-qwen/firewall"
	"github.com/pompon0/pompon0-qwen/settings"
	"github.com/pompon0/pompon0-qwen/terminal"
	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/ns"
	"golang.org/x/sys/unix"
)

const (
	internalFlag     = "--internal"
	internalConfigFD = 3
)

// commandArg encodes as a base64 string in JSON to preserve arbitrary argument bytes.
type commandArg string

func (a commandArg) MarshalJSON() ([]byte, error) {
	return json.Marshal([]byte(a))
}

func (a *commandArg) UnmarshalJSON(data []byte) error {
	var decoded []byte
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*a = commandArg(decoded)
	return nil
}

// Verify checks that the argument can be passed to a Linux process.
func (a commandArg) Verify() error {
	if strings.ContainsRune(string(a), 0) {
		return fmt.Errorf("argument contains a NUL byte")
	}
	return nil
}

func mapSlice[S, T any](s []S, f func(S) T) []T {
	t := make([]T, len(s))
	for i := range s {
		t[i] = f(s[i])
	}
	return t
}

type cmdLauncher struct {
	User      ns.User
	Arguments []commandArg
}

// Verify checks the caller IDs and forwarded arguments.
func (r cmdLauncher) Verify() error {
	if err := r.User.Verify(); err != nil {
		return fmt.Errorf("Verify(caller IDs): %w", err)
	}
	for i, arg := range r.Arguments {
		if err := arg.Verify(); err != nil {
			return fmt.Errorf("Verify(argument %d): %w", i, err)
		}
	}
	return nil
}

type qwenSessionConfig struct {
	Canary       utils.AbsPath // The host canary should be absent inside the container.
	EntryPoint   string
	LaunchDevpts terminal.FilesystemID
	Selected     *settings.Sandbox
	Policy       firewall.Firewall
}

// Verify checks the host canary, Qwen entry point, and endpoint and network settings.
func (r qwenSessionConfig) Verify() error {
	if !filepath.IsAbs(r.Canary.String()) || strings.ContainsRune(r.Canary.String(), 0) {
		return fmt.Errorf("host canary path %q must be an absolute path without NUL bytes", r.Canary)
	}
	if !filepath.IsLocal(r.EntryPoint) || strings.ContainsRune(r.EntryPoint, 0) {
		return fmt.Errorf("Qwen entry point %q must be relative to the installation directory and contain no NUL bytes", r.EntryPoint)
	}
	if r.Selected == nil {
		return fmt.Errorf("Qwen session requires a selected sandbox")
	}
	if r.LaunchDevpts == 0 {
		return fmt.Errorf("Qwen session requires the launcher's devpts filesystem ID")
	}
	if _, err := modelsURL(r.Selected.Endpoint); err != nil {
		return err
	}
	if err := effectiveQwenAPIKey(r.Selected.APIKey).Verify(); err != nil {
		return err
	}
	if err := r.Policy.Verify(); err != nil {
		return fmt.Errorf("Verify(network policy): %w", err)
	}
	return nil
}

type cmdContainer struct {
	Session qwenSessionConfig
	DryRun  bool
}

func (r cmdContainer) openRequest() (*os.File, error) {
	return openInternalRequest(cmdInternal{Container: utils.Some(r)})
}

type cmdInternal struct {
	Launcher  utils.Option[cmdLauncher]
	Container utils.Option[cmdContainer]
}

// Verify checks that the request has exactly one valid payload.
func (r cmdInternal) Verify() error {
	launcher, launch := r.Launcher.Get()
	container, init := r.Container.Get()
	if launch == init {
		return fmt.Errorf("internal request must specify exactly one of launcher or container")
	}
	if launch {
		return launcher.Verify()
	}
	if err := container.Session.Verify(); err != nil {
		return fmt.Errorf("Verify(Qwen session): %w", err)
	}
	return nil
}

// openInternalRequest writes JSON to an anonymous file for inheritance on FD 3.
func openInternalRequest(request cmdInternal) (*os.File, error) {
	if err := request.Verify(); err != nil {
		return nil, fmt.Errorf("Verify(outgoing internal request): %w", err)
	}
	fd, err := unix.MemfdCreate("qwen-box-invocation", unix.MFD_CLOEXEC)
	if err != nil {
		return nil, fmt.Errorf("MemfdCreate(internal request): %w", err)
	}
	file := os.NewFile(uintptr(fd), "qwen-box-invocation")
	if err := json.NewEncoder(file).Encode(request); err != nil {
		file.Close()
		return nil, fmt.Errorf("encode internal request: %w", err)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		file.Close()
		return nil, fmt.Errorf("Seek(internal request): %w", err)
	}
	return file, nil
}

func containerInitCommand() []string {
	return []string{sandboxLauncherPath.String(), internalFlag}
}

// readInternalRequest closes the inherited request before any workload starts.
func readInternalRequest() (cmdInternal, error) {
	file := os.NewFile(internalConfigFD, "qwen-box-invocation")
	defer file.Close()
	var request cmdInternal
	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		return cmdInternal{}, fmt.Errorf("decode internal request: %w", err)
	}
	if err := request.Verify(); err != nil {
		return cmdInternal{}, fmt.Errorf("Verify(incoming internal request): %w", err)
	}
	return request, nil
}

// runInternal dispatches the JSON request received on FD 3.
func runInternal(ctx context.Context) (int, error) {
	request, err := readInternalRequest()
	if err != nil {
		return 0, err
	}
	if launcher, launch := request.Launcher.Get(); launch {
		return 0, runInterruptible(ctx, func(ctx context.Context) error {
			return runSandboxCommand(ctx, launcher.User, mapSlice(launcher.Arguments, func(arg commandArg) string { return string(arg) }))
		})
	}
	if os.Getpid() != 1 {
		return 0, fmt.Errorf("container request requires PID 1")
	}
	container, _ := request.Container.Get()
	return runContainerCommand(ctx, container)
}
