package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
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

// Mount describes one rootfs entry. Set at most one of Host, File, and Symlink.
// With all three unset it creates a directory. Only host binds and inline
// files can be writable.
type Mount struct {
	Host     utils.Option[utils.AbsPath]
	File     utils.Option[[]byte]
	Symlink  utils.Option[utils.AbsPath] // Absolute target inside the container.
	Writable bool
}

// ContainerConfig describes the workload user, filesystem, and environment.
type ContainerConfig struct {
	Name             ContainerName
	User             ns.User
	NetNS            ns.NetNS
	Mounts           map[utils.AbsPath]Mount // Keyed by container destination.
	WorkingDirectory utils.AbsPath
	Environment      map[string]string
	ExtraFiles       []*os.File // Caller-owned files inherited by the container starting at FD 3.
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
	root := directory.Join("rootfs")
	spec, err := config.spec(root, cmd, terminal)
	if err != nil {
		return err
	}
	spec.Mounts, err = createRootFS(root, directory.Join("mount-sources"), config.Mounts, spec.Mounts)
	if err != nil {
		return err
	}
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

// createRootFS builds the rootfs inside the private bundle and appends its bind mounts.
func createRootFS(path, mountSources utils.AbsPath, entries map[utils.AbsPath]Mount, mounts []specs.Mount) ([]specs.Mount, error) {
	if _, err := path.MkdirAll(0o700); err != nil {
		return nil, fmt.Errorf("MkdirAll(rootfs): %w", err)
	}
	root, err := path.OpenRoot()
	if err != nil {
		return nil, fmt.Errorf("OpenRoot(rootfs): %w", err)
	}
	defer root.Close()
	// Sorting destinations places parent mounts before nested mounts.
	for _, target := range slices.Sorted(maps.Keys(entries)) {
		name, err := rootFSRelativePath(target)
		if err != nil {
			return nil, err
		}
		entry := entries[target]
		source, hasHost := entry.Host.Get()
		content, hasFile := entry.File.Get()
		linkTarget, hasSymlink := entry.Symlink.Get()
		if (hasHost && (hasFile || hasSymlink)) || (hasFile && hasSymlink) {
			return nil, fmt.Errorf("mount %q can specify at most one of Host, File, and Symlink", target)
		}
		switch {
		case hasHost:
			if !filepath.IsAbs(source.String()) {
				return nil, fmt.Errorf("host mount %q requires an absolute source, got %q", target, source)
			}
		case hasSymlink:
			if !filepath.IsAbs(linkTarget.String()) {
				return nil, fmt.Errorf("rootfs symlink %q requires an absolute target, got %q", target, linkTarget)
			}
			if err := root.MkdirAll(filepath.Dir(name), 0o700); err != nil {
				return nil, fmt.Errorf("MkdirAll(symlink parent for %q): %w", target, err)
			}
			if err := root.Symlink(linkTarget.String(), name); err != nil {
				return nil, fmt.Errorf("Symlink(rootfs link %q): %w", target, err)
			}
			continue
		case hasFile:
			if err := root.MkdirAll(filepath.Dir(name), 0o700); err != nil {
				return nil, fmt.Errorf("MkdirAll(inline file parent for %q): %w", target, err)
			}
			source = path.Join(name)
			file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if err != nil {
				return nil, fmt.Errorf("OpenFile(inline file %q): %w", target, err)
			}
			_, writeErr := file.Write(content)
			if err := errors.Join(writeErr, file.Close()); err != nil {
				return nil, fmt.Errorf("WriteFile(inline file %q): %w", target, err)
			}
			covered := slices.ContainsFunc(mounts, func(parent specs.Mount) bool {
				return strings.HasPrefix("/"+name+"/", strings.TrimSuffix(filepath.Clean(parent.Destination), "/")+"/")
			})
			if !entry.Writable && !covered {
				continue
			}
			if covered {
				// crun resolves the bind source after applying earlier mounts.
				// Keep an alias to the same file outside the covered tree.
				if _, err := mountSources.MkdirAll(0o700); err != nil {
					return nil, fmt.Errorf("MkdirAll(bind sources): %w", err)
				}
				alias := mountSources.Join(strconv.Itoa(len(mounts)))
				if err := os.Link(source.String(), alias.String()); err != nil {
					return nil, fmt.Errorf("Link(bind source for %q): %w", target, err)
				}
				source = alias
			}
		default:
			if err := root.MkdirAll(name, 0o700); err != nil {
				return nil, fmt.Errorf("MkdirAll(rootfs directory %q): %w", target, err)
			}
			continue
		}
		options := []string{"rbind"}
		if entry.Writable {
			options = append(options, "rw")
		} else {
			options = append(options, "rro")
		}
		mounts = append(mounts, specs.Mount{
			Destination: target.String(), Type: "bind", Source: source.String(), Options: options,
		})
	}
	return mounts, nil
}

// rootFSRelativePath converts a container path for use with os.Root.
func rootFSRelativePath(path utils.AbsPath) (string, error) {
	if !filepath.IsAbs(path.String()) {
		return "", fmt.Errorf("rootfs path %q must be absolute", path)
	}
	return filepath.Rel("/", path.String())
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
func (config ContainerConfig) spec(root utils.AbsPath, cmd []string, terminal bool) (specs.Spec, error) {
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
		Root:     &specs.Root{Path: root.String(), Readonly: true},
		Process:  process,
		Hostname: "qwen-box",
		// crun creates these mount points when applying the OCI configuration.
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
