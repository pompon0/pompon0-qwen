package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/pompon0/pompon0-qwen/tools"
	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/scope"
	"golang.org/x/sys/unix"
)

// runSandboxContainer configures the container, applies the firewall, and reaps the workload before cleanup.
func runSandboxContainer(ctx context.Context, config Config, runDir, qwenInstallation utils.AbsPath, cmd []string, policy Firewall) error {
	name := tools.ContainerName("qwen-box-" + strings.ToLower(rand.Text()))
	mounts := map[utils.AbsPath]tools.Mount{
		config.Home:    {Source: config.sandboxHome(), Writable: true},
		config.Project: {Source: config.Project, Writable: true},
	}
	mounts["/dev/net/tun"] = tools.Mount{Source: "/dev/net/tun", Writable: true}
	mounts["/usr"] = tools.Mount{Source: "/usr"}
	mounts[tools.QwenInstallPath] = tools.Mount{Source: qwenInstallation}
	// Protect repository metadata within the otherwise writable project.
	// A bind mount also supports the .git file used by worktrees/submodules.
	gitPath := config.Project.Join(".git")
	mounts[gitPath] = tools.Mount{Source: gitPath}
	// Protect host configuration while leaving Qwen's sessions, logs, and
	// credentials writable in shared launcher-owned state.
	paths, err := tools.QwenConfigPaths(config.Home)
	if err != nil {
		return err
	}
	for _, path := range paths {
		mounts[path] = tools.Mount{Source: path}
	}
	// Share only the /etc inputs needed by host tools:
	//   - ssl/certs and ca-certificates provide host CA trust material for TLS.
	// Keep them read-only to protect lookup configuration and certificate trust.
	// Mounting all of /etc would also expose unrelated host configuration and
	// potentially secrets; read-only mounts do not prevent reads. DNS, hosts,
	// and user/group files are generated separately for the sandbox.
	for _, path := range []utils.AbsPath{"/etc/ssl/certs", "/etc/ca-certificates"} {
		if _, err := os.Stat(path.String()); err == nil {
			mounts[path] = tools.Mount{Source: path}
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("Stat(%s): %w", path, err)
		}
	}
	// The trusted launcher installs the firewall before executing the workload.
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("Executable(): %w", err)
	}
	launcher, err := utils.NewAbsPath(executable)
	if err != nil {
		return fmt.Errorf("NewAbsPath(launcher): %w", err)
	}
	mounts[sandboxLauncherPath] = tools.Mount{Source: launcher}
	container := tools.ContainerConfig{
		Name:             name,
		User:             tools.ContainerUser{UID: os.Getuid(), GID: os.Getgid()},
		RootFS:           runDir.Join("rootfs"),
		WorkingDirectory: config.WorkingDirectory,
		Environment:      config.Environment(),
		Mounts:           mounts,
	}
	plan := sandboxLaunch{
		Crun:            tools.Crun{Executable: config.Tools.Crun},
		PastaExecutable: config.Tools.Pasta,
		Container:       container,
		Cmd:             containerInitCommand(cmd),
		Firewall:        policy,
	}
	return plan.start(ctx, launcher, runDir)
}

type sandboxLaunch struct {
	Crun            tools.Crun
	PastaExecutable utils.AbsPath
	Container       tools.ContainerConfig
	Cmd             []string
	Firewall        Firewall
}

func readSandboxLaunch(input io.Reader) (sandboxLaunch, error) {
	var plan sandboxLaunch
	decoder := json.NewDecoder(input)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&plan); err != nil {
		return sandboxLaunch{}, fmt.Errorf("Decode(sandbox setup): %w", err)
	}
	return plan, nil
}

// start creates the management user namespace and passes setup data on fd 3,
// leaving stdin available for the interactive workload.
func (plan sandboxLaunch) start(ctx context.Context, launcher, runDir utils.AbsPath) error {
	file, err := os.CreateTemp(runDir.String(), "setup-")
	if err != nil {
		return fmt.Errorf("CreateTemp(sandbox setup): %w", err)
	}
	defer file.Close()
	if err := os.Remove(file.Name()); err != nil {
		return fmt.Errorf("Remove(sandbox setup): %w", err)
	}
	if err := json.NewEncoder(file).Encode(plan); err != nil {
		return fmt.Errorf("Encode(sandbox setup): %w", err)
	}
	if _, err := file.Seek(0, 0); err != nil {
		return fmt.Errorf("Seek(sandbox setup): %w", err)
	}

	cmd := exec.CommandContext(ctx, launcher.String(), string(ModeNetworkSetup))
	cmd.ExtraFiles = []*os.File{file}
	// The management process needs namespace UID 0 for crun.
	// crun maps it back to the caller's numeric identity for the workload.
	user := plan.Container.User
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: user.UID, Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: user.GID, Size: 1}},
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	// Leave time for the helper to reap crun and run its cleanup command.
	cmd.WaitDelay = 40 * time.Second
	return workloadStatus(ctx, cmd.Run())
}

// runNetworkSetup creates and firewalls a new network namespace before running crun.
func runNetworkSetup(ctx context.Context, plan sandboxLaunch) error {
	if uid := os.Geteuid(); uid != 0 {
		return fmt.Errorf("network setup requires effective UID 0 in the setup user namespace, got %d", uid)
	}
	return scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		runtime.LockOSThread()
		if err := unix.Unshare(unix.CLONE_NEWNET); err != nil {
			runtime.UnlockOSThread()
			return fmt.Errorf("Unshare(sandbox network namespace): %w", err)
		}
		// Keep this thread in the new network namespace. crun inherits it,
		// and the Go runtime discards the thread when this goroutine exits.
		if err := plan.Firewall.install(); err != nil {
			return err
		}
		const pingGroupRange = "/proc/sys/net/ipv4/ping_group_range"
		// GID 0 here maps to the workload's original GID in its user namespace.
		if err := os.WriteFile(pingGroupRange, []byte("0 0\n"), 0o600); err != nil {
			if !errors.Is(err, unix.EROFS) {
				return fmt.Errorf("WriteFile(ping_group_range): %w", err)
			}
			// A nested launcher can inherit a read-only /proc/sys mount.
			slog.DebugContext(ctx, "cannot enable unprivileged ping sockets on read-only procfs")
		}
		const proc utils.AbsPath = "/proc"
		netns := proc.Join(fmt.Sprintf("%d/task/%d/ns/net", os.Getpid(), unix.Gettid()))
		pasta := tools.NewPasta(plan.PastaExecutable, netns)
		s.SpawnBg(func() error {
			// This goroutine starts on a different thread with the host network.
			return pasta.Run(ctx)
		})
		if err := pasta.WaitForReady(ctx); err != nil {
			return err
		}
		stdio := utils.Some(tools.Stdio{Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr})
		return workloadStatus(ctx, plan.Crun.Run(ctx, plan.Container, plan.Cmd, stdio))
	})
}

// workloadStatus normalizes process exit codes at the launcher boundary.
func workloadStatus(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		if errors.Is(err, ctx.Err()) {
			return err
		}
		if _, ok := err.(*exec.ExitError); ok {
			return ctx.Err()
		}
		return errors.Join(ctx.Err(), err)
	}
	if exited, ok := errors.AsType[*exec.ExitError](err); ok {
		code := exited.ExitCode()
		if status, ok := exited.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			code = 128 + int(status.Signal())
		}
		if err != exited {
			return errors.Join(codeError(code), err)
		}
		return codeError(code)
	}
	return fmt.Errorf("run sandbox process: %w", err)
}
