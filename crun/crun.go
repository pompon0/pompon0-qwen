// Package crun builds OCI bundles and runs containers with crun.
package crun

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
	"github.com/pompon0/pompon0-qwen/internal/entrypoint"
	"github.com/pompon0/pompon0-qwen/sysctl"
	"github.com/pompon0/pompon0-qwen/terminal"
	"github.com/pompon0/pompon0-qwen/tools"
	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/ns"
	"github.com/pompon0/pompon0-qwen/utils/scope"
	"github.com/pompon0/pompon0-qwen/utils/unixconn"
)

const (
	crunContainerID = "qwen-box" // Each run has its own runtime state directory.
	controlTimeout  = 30 * time.Second
	shutdownTimeout = 3 * time.Second
)

// Mount describes one rootfs entry. Set at most one of Host, File, and Symlink.
// With all three unset it creates a directory. Only host binds and inline
// files can be writable.
type Mount struct {
	Host     utils.Option[utils.AbsPath]
	File     utils.Option[[]byte]
	Symlink  utils.Option[utils.AbsPath] // Absolute target inside the container.
	Writable bool
}

// CrunConfig describes the crun executable and the workload it runs.
type CrunConfig struct {
	Crun             utils.AbsPath
	Cmd              []string
	User             ns.User
	NetNS            ns.NetNS
	Mounts           map[utils.AbsPath]Mount // Keyed by container destination.
	WorkingDirectory utils.AbsPath
	Environment      map[string]string
	Files            []*os.File // Caller-owned files indexed by container descriptor.
}

// RunEntrypoint preserves the startup listener as FD 3 and forwards shutdown.
func (config *CrunConfig) RunEntrypoint(ctx context.Context, call entrypoint.Call) error {
	invocationConfig := *config
	invocationConfig.Environment = make(map[string]string, len(config.Environment)+1)
	maps.Copy(invocationConfig.Environment, config.Environment)
	maps.Copy(invocationConfig.Environment, call.Environment())
	return invocationConfig.runWithInternalFiles(ctx, call.Files())
}

// Run starts the workload in the configured network namespace and waits for cleanup.
// crun requires effective UID 0 in the launcher-created setup user namespace.
func (config *CrunConfig) Run(ctx context.Context) error {
	return config.runWithInternalFiles(ctx, nil)
}

func (config *CrunConfig) runWithInternalFiles(ctx context.Context, invocationFiles []*os.File) error {
	if uid := os.Geteuid(); uid != 0 {
		return fmt.Errorf("CrunConfig.Run requires effective UID 0 in the setup user namespace, got %d", uid)
	}
	var streams terminal.Terminal
	standardCount := copy(streams[:], config.Files)
	preserved := config.Files[standardCount:]
	hasTerminal := false
	for fd, file := range config.Files {
		tty, err := terminal.VerifyStream(file)
		if err != nil {
			return fmt.Errorf("verify fd %d: %w", fd, err)
		}
		if !tty {
			continue
		}
		if fd >= standardCount {
			return fmt.Errorf("cannot preserve terminal fd %d above stderr", fd)
		}
		hasTerminal = true
	}
	if len(invocationFiles) != 0 {
		if len(preserved) != 0 {
			return errors.New("pass entry point files through its invocation socket")
		}
		preserved = invocationFiles
	}
	if standardCount < len(streams) {
		null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
		if err != nil {
			return fmt.Errorf("OpenFile(/dev/null): %w", err)
		}
		defer null.Close()
		for i := range streams[standardCount:] {
			streams[standardCount+i] = null
		}
	}
	if !hasTerminal {
		return config.run(ctx, streams, preserved)
	}
	// Keep the PTY open while crun handles SIGTERM. Closing it during
	// command cancellation can send SIGHUP to the container first.
	return streams.WithRelay(context.WithoutCancel(ctx), terminal.TransportMode, func(relayCtx context.Context, relayed terminal.Terminal) error {
		return scope.Run(relayCtx, func(relayCtx context.Context, s scope.Scope) error {
			commandCtx, cancel := context.WithCancelCause(ctx)
			defer cancel(nil)
			s.SpawnBg(func() error {
				<-relayCtx.Done()
				cancel(context.Cause(relayCtx))
				return nil
			})
			return config.run(commandCtx, relayed, preserved)
		})
	})
}

func (config *CrunConfig) run(ctx context.Context, standard terminal.Terminal, preserved []*os.File) (err error) {
	path, err := os.MkdirTemp("/tmp", "qwen-box-crun-")
	if err != nil {
		return fmt.Errorf("MkdirTemp(crun bundle): %w", err)
	}
	directory, err := utils.ResolveAbsPath(path)
	if err != nil {
		return errors.Join(fmt.Errorf("ResolveAbsPath(crun bundle): %w", err), os.RemoveAll(path))
	}
	stateDir := directory.Join("state")
	keepBundle := false
	defer func() {
		if keepBundle {
			return
		}
		if cleanupErr := os.RemoveAll(path); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("RemoveAll(crun bundle): %w", cleanupErr))
		}
	}()
	if err := stateDir.Mkdir(0o700); err != nil {
		return fmt.Errorf("Mkdir(crun state): %w", err)
	}
	return sysctl.WithProc(ctx, func(ctx context.Context, proc sysctl.Proc) (err error) {
		process, err := config.start(ctx, directory, stateDir, standard, preserved, proc)
		if err != nil {
			return err
		}
		defer func() {
			// If removal fails, keep the state directory so the container can still be found.
			if removeErr := config.remove(ctx, stateDir); removeErr != nil {
				keepBundle = true
				err = errors.Join(err, fmt.Errorf("remove container %s (state %s): %w", crunContainerID, stateDir, removeErr))
			}
		}()
		processErr := process.Wait()
		if ctx.Err() != nil && context.Cause(ctx) != unixconn.ErrChildShutdown {
			return ctx.Err()
		}
		return processErr
	})
}

func (config *CrunConfig) start(ctx context.Context, directory, stateDir utils.AbsPath, standard terminal.Terminal, preserved []*os.File, proc sysctl.Proc) (*exec.Cmd, error) {
	root := directory.Join("rootfs")
	spec, err := config.spec(root, proc)
	if err != nil {
		return nil, err
	}
	for path := range config.Mounts {
		for _, mount := range proc.Mounts {
			if path.Overlap(utils.AbsPath(mount.Destination)) {
				return nil, fmt.Errorf("mount %s overlaps a reserved procfs path", path)
			}
		}
	}
	spec.Mounts, err = createRootFS(root, directory.Join("mount-sources"), config.Mounts, spec.Mounts)
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(spec)
	if err != nil {
		return nil, fmt.Errorf("Marshal(OCI config): %w", err)
	}
	if err := os.WriteFile(directory.Join("config.json").String(), data, 0o600); err != nil {
		return nil, fmt.Errorf("WriteFile(OCI config): %w", err)
	}

	runArgs := []string{"run", "--bundle", directory.String()}
	if len(preserved) != 0 {
		// Pass explicitly supplied descriptors above the workload's standard streams.
		runArgs = append(runArgs, "--preserve-fds", strconv.Itoa(len(preserved)))
	}
	process := config.command(ctx, stateDir, append(runArgs, crunContainerID)...)
	process.ExtraFiles = preserved
	// Pass non-terminal descriptors as supplied. Terminal streams use the
	// launcher PTY slave, which init relays to the workload's private PTY.
	process.Stdin, process.Stdout, process.Stderr = standard[0], standard[1], standard[2]

	// Let crun forward SIGTERM and reap the workload. Force-delete any surviving
	// container state after the runtime exits, including after a partial startup.
	process.Cancel = func() error { return process.Process.Signal(syscall.SIGTERM) }
	process.WaitDelay = shutdownTimeout
	if err := config.NetNS.Start(process); err != nil {
		return nil, fmt.Errorf("NetNS.Start(crun run): %w", err)
	}
	return process, nil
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
func (config *CrunConfig) command(ctx context.Context, stateDir utils.AbsPath, args ...string) *exec.Cmd {
	// Disable container cgroups and keep state independent of XDG_RUNTIME_DIR.
	options := []string{"--cgroup-manager=disabled", "--root", stateDir.String()}
	cmd := exec.CommandContext(ctx, config.Crun.String(), append(options, args...)...)
	// Workload environment comes from the bundle. Keep runtime settings independent
	// of host environment variables, including systemd notification sockets.
	cmd.Env = []string{}
	return cmd
}

// remove uses a fresh context so cleanup also runs after cancellation.
func (config *CrunConfig) remove(ctx context.Context, stateDir utils.AbsPath) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), controlTimeout)
	defer cancel()
	// A forced delete succeeds when crun run has already removed the container.
	output, err := config.command(ctx, stateDir, "delete", "--force", crunContainerID).CombinedOutput()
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
func (config *CrunConfig) spec(root utils.AbsPath, proc sysctl.Proc) (specs.Spec, error) {
	if err := config.User.Verify(); err != nil {
		return specs.Spec{}, fmt.Errorf("Verify(container user): %w", err)
	}
	uid, gid := config.User.UID, config.User.GID
	process := &specs.Process{
		User:            specs.User{UID: uid, GID: gid, Umask: new(uint32(0o077))},
		Args:            config.Cmd,
		Cwd:             config.WorkingDirectory.String(),
		Capabilities:    &specs.LinuxCapabilities{},
		NoNewPrivileges: true,
	}
	for _, key := range slices.Sorted(maps.Keys(config.Environment)) {
		process.Env = append(process.Env, key+"="+config.Environment[key])
	}

	spec := specs.Spec{
		Version: "1.0.2",
		Root:    &specs.Root{Path: root.String(), Readonly: true},
		Process: process,
		// A nested crun inherits the outer seccomp filter, which denies
		// sethostname even in a new UTS namespace. Leave the inherited name.
		// Hostname: "qwen-box",
		// crun creates these mount points when applying the OCI configuration.
		Mounts: []specs.Mount{
			{Destination: "/sys", Type: "sysfs", Source: "sysfs", Options: []string{"nosuid", "noexec", "nodev", "ro"}},
			{Destination: "/sys/fs/cgroup", Type: "cgroup", Source: "cgroup", Options: []string{"nosuid", "noexec", "nodev", "ro"}},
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
			// Inherit the prepared network namespace and cgroup membership.
			Namespaces: []specs.LinuxNamespace{
				{Type: specs.UserNamespace}, {Type: specs.MountNamespace},
				proc.PIDNamespace, {Type: specs.IPCNamespace}, {Type: specs.UTSNamespace},
				{Type: specs.CgroupNamespace},
			},
			// The broker locks the procfs masks and read-only mounts before handing over the tree.
			MaskedPaths: []string{"/sys/firmware", "/sys/devices/virtual/powercap"},
		},
	}
	spec.Mounts = append(proc.Mounts[:], spec.Mounts...)
	// Translate the distribution's containers-common profile to OCI seccomp
	// rules for this architecture and the workload's empty capability set.
	profile, err := tools.SeccompProfile.ReadFile()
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
