package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/moby/profiles/seccomp"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/ns"
	"golang.org/x/sys/unix"
)

const (
	seccompProfile utils.AbsPath = "/usr/share/containers/seccomp.json"

	controlTimeout  = 30 * time.Second
	shutdownTimeout = 3 * time.Second
)

// Crun runs a local OCI bundle as namespace root.
type Crun struct {
	Executable utils.AbsPath
}

// Stdio provides caller-owned file handles for the container workload.
type Stdio struct {
	Stdin, Stdout, Stderr *os.File
}

// ContainerName identifies a container within the runtime's private state directory.
type ContainerName string

// Mount binds a host source path into the container. It is read-only by default.
type Mount struct {
	Host     utils.AbsPath
	Writable bool
}

// ContainerConfig describes the workload user, filesystem, and environment.
type ContainerConfig struct {
	Name             ContainerName
	User             ns.User
	NetNS            ns.NetNS
	RootFS           utils.AbsPath
	WorkingDirectory utils.AbsPath
	Environment      map[string]string
	Mounts           map[utils.AbsPath]Mount // Keyed by container destination.
	ExtraFiles       []*os.File              // Caller-owned files inherited by the container starting at FD 3.
}

// Run starts the workload in the configured network namespace and waits for cleanup.
// crun requires effective UID 0 in the launcher-created setup user namespace.
// An unset stdio runs unattended with stdin, stdout, and stderr connected to the null device.
func (c Crun) Run(ctx context.Context, config ContainerConfig, cmd []string, stdio utils.Option[Stdio]) (err error) {
	if uid := os.Geteuid(); uid != 0 {
		return fmt.Errorf("Crun.Run requires effective UID 0 in the setup user namespace, got %d", uid)
	}
	streams, attached := stdio.Get()
	terminal := false
	if attached {
		// Request a TTY only when the supplied stdin and stdout are both terminals.
		_, stdinErr := unix.IoctlGetTermios(int(streams.Stdin.Fd()), unix.TCGETS)
		_, stdoutErr := unix.IoctlGetTermios(int(streams.Stdout.Fd()), unix.TCGETS)
		terminal = stdinErr == nil && stdoutErr == nil
	}
	spec, err := config.spec(cmd, terminal)
	if err != nil {
		return err
	}
	path, err := os.MkdirTemp("/tmp", "qwen-box-crun-")
	if err != nil {
		return fmt.Errorf("MkdirTemp(crun bundle): %w", err)
	}
	directory, err := utils.NewAbsPath(path)
	if err != nil {
		return errors.Join(fmt.Errorf("NewAbsPath(crun bundle): %w", err), os.RemoveAll(path))
	}
	cleanupContainer := false
	defer func() {
		// If removal fails, keep the state directory so the container can still be found.
		if cleanupContainer {
			if cleanupErr := c.remove(ctx, directory, config.Name); cleanupErr != nil {
				err = errors.Join(err, fmt.Errorf("remove container %s (state %s): %w", config.Name, directory.Join("state"), cleanupErr))
				return
			}
		}
		if cleanupErr := os.RemoveAll(path); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("RemoveAll(crun bundle): %w", cleanupErr))
		}
	}()
	data, err := json.Marshal(spec)
	if err != nil {
		return fmt.Errorf("Marshal(OCI config): %w", err)
	}
	if err := os.WriteFile(directory.Join("config.json").String(), data, 0o600); err != nil {
		return fmt.Errorf("WriteFile(OCI config): %w", err)
	}

	runArgs := []string{"run", "--bundle", directory.String()}
	if len(config.ExtraFiles) != 0 {
		// Pass configuration separately from the workload's streams and terminal.
		runArgs = append(runArgs, "--preserve-fds", strconv.Itoa(len(config.ExtraFiles)))
	}
	process := c.command(ctx, directory, append(runArgs, string(config.Name))...)
	process.ExtraFiles = config.ExtraFiles
	if attached {
		process.Stdin, process.Stdout, process.Stderr = streams.Stdin, streams.Stdout, streams.Stderr
	}
	// Let crun forward SIGTERM and reap the workload. Force-delete any surviving
	// container state after the runtime exits, including after a partial startup.
	process.Cancel = func() error { return process.Process.Signal(syscall.SIGTERM) }
	process.WaitDelay = shutdownTimeout
	if err := config.NetNS.Start(process); err != nil {
		return fmt.Errorf("NetNS.Start(crun run): %w", err)
	}
	cleanupContainer = true
	err = process.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// command shares the private runtime state between startup and cleanup.
func (c Crun) command(ctx context.Context, directory utils.AbsPath, args ...string) *exec.Cmd {
	// Disable container cgroups and keep state independent of XDG_RUNTIME_DIR.
	options := []string{"--cgroup-manager=disabled", "--root", directory.Join("state").String()}
	cmd := exec.CommandContext(ctx, c.Executable.String(), append(options, args...)...)
	// Workload environment comes from the bundle. Keep runtime settings independent
	// of host environment variables, including systemd notification sockets.
	cmd.Env = []string{}
	return cmd
}

// remove uses a fresh context so cleanup also runs after cancellation.
func (c Crun) remove(ctx context.Context, directory utils.AbsPath, name ContainerName) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), controlTimeout)
	defer cancel()
	// A forced delete succeeds when crun run has already removed the container.
	output, err := c.command(ctx, directory, "delete", "--force", string(name)).CombinedOutput()
	if err == nil {
		return nil
	}
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		// Cleanup diagnostics must not be interpreted as the workload's exit status.
		return fmt.Errorf("crun delete: %v (%s)", exit, strings.TrimSpace(string(output)))
	}
	return fmt.Errorf("crun delete: %w", err)
}

// spec builds the OCI configuration for the generated root filesystem.
func (config ContainerConfig) spec(cmd []string, terminal bool) (specs.Spec, error) {
	if err := config.User.Verify(); err != nil {
		return specs.Spec{}, fmt.Errorf("Verify(container user): %w", err)
	}
	uid, gid := config.User.UID, config.User.GID
	process := &specs.Process{
		Terminal:        terminal,
		User:            specs.User{UID: uid, GID: gid, Umask: new(uint32(0o077))},
		Args:            cmd,
		Cwd:             config.WorkingDirectory.String(),
		Capabilities:    &specs.LinuxCapabilities{},
		NoNewPrivileges: true,
	}
	for _, key := range slices.Sorted(maps.Keys(config.Environment)) {
		process.Env = append(process.Env, key+"="+config.Environment[key])
	}

	spec := specs.Spec{
		Version:  "1.0.2",
		Root:     &specs.Root{Path: config.RootFS.String(), Readonly: true},
		Process:  process,
		Hostname: "qwen-box",
		Mounts: []specs.Mount{
			{Destination: "/proc", Type: "proc", Source: "proc", Options: []string{"nosuid", "noexec", "nodev"}},
			{Destination: "/sys", Type: "sysfs", Source: "sysfs", Options: []string{"nosuid", "noexec", "nodev", "ro"}},
			{Destination: "/dev", Type: "tmpfs", Source: "tmpfs", Options: []string{"nosuid", "mode=0755", "size=64m"}},
			{Destination: "/dev/pts", Type: "devpts", Source: "devpts", Options: []string{"nosuid", "noexec", "newinstance", "ptmxmode=0666", "mode=0620"}},
			{Destination: "/dev/shm", Type: "tmpfs", Source: "shm", Options: []string{"nosuid", "noexec", "nodev", "mode=1777", "size=64m"}},
			{Destination: "/dev/mqueue", Type: "mqueue", Source: "mqueue", Options: []string{"nosuid", "noexec", "nodev"}},
			{Destination: "/tmp", Type: "tmpfs", Source: "tmpfs", Options: []string{"nosuid", "nodev", "mode=1777"}},
			{Destination: "/run", Type: "tmpfs", Source: "tmpfs", Options: []string{"nosuid", "nodev", "mode=1777"}},
		},
		Linux: &specs.Linux{
			// Reverse the management mapping, preserving workspace ownership and
			// the nonzero UID needed for the workload's own child UID mappings.
			UIDMappings: []specs.LinuxIDMapping{{ContainerID: uid, HostID: 0, Size: 1}},
			GIDMappings: []specs.LinuxIDMapping{{ContainerID: gid, HostID: 0, Size: 1}},
			// Inherit the prepared network namespace and the caller's cgroup.
			Namespaces: []specs.LinuxNamespace{
				{Type: specs.UserNamespace}, {Type: specs.MountNamespace},
				{Type: specs.PIDNamespace}, {Type: specs.IPCNamespace}, {Type: specs.UTSNamespace},
			},
			MaskedPaths: []string{
				"/proc/acpi", "/proc/asound", "/proc/kcore", "/proc/keys", "/proc/latency_stats",
				"/proc/sched_debug", "/proc/scsi", "/proc/timer_list", "/proc/timer_stats",
				"/sys/firmware", "/sys/devices/virtual/powercap",
			},
			ReadonlyPaths: []string{"/proc/bus", "/proc/fs", "/proc/irq", "/proc/sys", "/proc/sysrq-trigger"},
		},
	}
	// Sorting destinations places parent mounts before nested mounts.
	for _, target := range slices.Sorted(maps.Keys(config.Mounts)) {
		mount := config.Mounts[target]
		options := []string{"rbind"}
		if mount.Writable {
			options = append(options, "rw")
		} else {
			options = append(options, "rro")
		}
		spec.Mounts = append(spec.Mounts, specs.Mount{
			Destination: target.String(), Type: "bind", Source: mount.Host.String(), Options: options,
		})
	}

	// Translate the distribution's containers-common profile to OCI seccomp
	// rules for this architecture and the workload's empty capability set.
	profile, err := os.ReadFile(seccompProfile.String())
	if err != nil {
		return specs.Spec{}, fmt.Errorf("ReadFile(seccomp profile): %w", err)
	}
	spec.Linux.Seccomp, err = seccomp.LoadProfile(string(profile), &spec)
	if err != nil {
		return specs.Spec{}, fmt.Errorf("LoadProfile(seccomp): %w", err)
	}
	if spec.Linux.Seccomp == nil {
		return specs.Spec{}, errors.New("seccomp profile is empty")
	}
	return spec, nil
}
