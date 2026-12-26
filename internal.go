package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"strings"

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
	User      ns.User      `json:"user"`
	Arguments []commandArg `json:"arguments"`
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

type cmdHealthCheck struct {
	Canary         utils.AbsPath        `json:"canary"` // The host canary should be absent inside the container.
	EntryPoint     string               `json:"entryPoint"`
	Endpoint       string               `json:"endpoint"`
	APIKey         qwenAPIKey           `json:"apiKey"`
	Model          utils.Option[string] `json:"model,omitzero"`
	AllowedPublic  bool                 `json:"allowedPublic"`
	AllowedPrivate bool                 `json:"allowedPrivate"`
	Allowed        []netip.AddrPort     `json:"allowed,omitempty"`
}

// Verify checks the host canary, Qwen entry point, and endpoint and network settings.
func (r cmdHealthCheck) Verify() error {
	if !filepath.IsAbs(r.Canary.String()) || strings.ContainsRune(r.Canary.String(), 0) {
		return fmt.Errorf("host canary path %q must be an absolute path without NUL bytes", r.Canary)
	}
	if !filepath.IsLocal(r.EntryPoint) || strings.ContainsRune(r.EntryPoint, 0) {
		return fmt.Errorf("Qwen entry point %q must be relative to the installation directory and contain no NUL bytes", r.EntryPoint)
	}
	if _, err := modelsURL(r.Endpoint); err != nil {
		return err
	}
	if err := r.APIKey.Verify(); err != nil {
		return err
	}
	for _, address := range r.Allowed {
		if !address.IsValid() || address.Port() == 0 || address.Addr().Zone() != "" {
			return fmt.Errorf("invalid health-check endpoint %s", address)
		}
	}
	return nil
}

type cmdContainer struct {
	Workload    utils.Option[[]commandArg]   `json:"workload,omitzero"`
	HealthCheck utils.Option[cmdHealthCheck] `json:"healthCheck,omitzero"`
}

// Verify checks that the container has exactly one valid action.
func (r cmdContainer) Verify() error {
	probe, hasHealthCheck := r.HealthCheck.Get()
	workload, hasWorkload := r.Workload.Get()
	if hasHealthCheck == hasWorkload {
		return fmt.Errorf("container request must specify exactly one of workload or health check")
	}
	if hasHealthCheck {
		return probe.Verify()
	}
	if len(workload) == 0 || len(workload[0]) == 0 {
		return fmt.Errorf("workload requires an executable")
	}
	for i, arg := range workload {
		if err := arg.Verify(); err != nil {
			return fmt.Errorf("Verify(argument %d): %w", i, err)
		}
	}
	return nil
}

type cmdInternal struct {
	Launcher  utils.Option[cmdLauncher]  `json:"launcher,omitzero"`
	Container utils.Option[cmdContainer] `json:"container,omitzero"`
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
	return container.Verify()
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
	if probe, healthCheck := container.HealthCheck.Get(); healthCheck {
		return 0, runInterruptible(ctx, func(ctx context.Context) error {
			return runHealthCheckCommand(ctx, probe)
		})
	}
	workload, _ := container.Workload.Get()
	return runContainerInit(ctx, mapSlice(workload, func(arg commandArg) string { return string(arg) }))
}
