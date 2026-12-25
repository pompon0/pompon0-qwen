package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/pompon0/pompon0-qwen/firewall"
	"github.com/pompon0/pompon0-qwen/tools"
	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/ns"
	"github.com/pompon0/pompon0-qwen/utils/scope"
	"golang.org/x/sys/unix"
)

// runSandboxContainer configures the container, applies the firewall, and reaps the workload before cleanup.
func runSandboxContainer(ctx context.Context, config Config, user tools.ContainerUser, runDir, qwenInstallation utils.AbsPath, cmd []string, policy firewall.Firewall) error {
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
		User:             user,
		RootFS:           runDir.Join("rootfs"),
		WorkingDirectory: config.WorkingDirectory,
		Environment:      config.Environment(),
		Mounts:           mounts,
	}
	return runSandboxSupervisor(ctx, config.Tools, container, containerInitCommand(cmd), policy)
}

// sandboxProcess runs the launcher executable in the setup user and mount namespaces.
func sandboxProcess(ctx context.Context, arguments []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "/proc/self/exe", arguments...)
	// crun needs namespace UID 0. Keep the same underlying host identity.
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
	}
	return cmd
}

// startSandbox forwards the original arguments to the supervisor and waits for it.
func startSandbox(ctx context.Context, arguments []string) error {
	cmd := sandboxProcess(ctx, append([]string{string(ModeSandbox)}, arguments...))
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	// Leave time for the supervisor to reap crun and run its cleanup command.
	cmd.WaitDelay = 40 * time.Second
	return workloadStatus(ctx, cmd.Run())
}

// sandboxUser reads the caller's IDs from the supervisor's single-ID mappings.
func sandboxUser() (tools.ContainerUser, error) {
	if uid := os.Geteuid(); uid != 0 {
		return tools.ContainerUser{}, fmt.Errorf("sandbox supervisor requires effective UID 0 in the setup user namespace, got %d", uid)
	}
	uid, err := mappedHostID("/proc/self/uid_map")
	if err != nil {
		return tools.ContainerUser{}, err
	}
	if uid == 0 {
		return tools.ContainerUser{}, errors.New("run as your ordinary host user, without sudo")
	}
	gid, err := mappedHostID("/proc/self/gid_map")
	if err != nil {
		return tools.ContainerUser{}, err
	}
	return tools.ContainerUser{UID: uid, GID: gid}, nil
}

// mappedHostID returns the parent-namespace ID mapped to namespace ID 0.
func mappedHostID(path utils.AbsPath) (int, error) {
	data, err := os.ReadFile(path.String())
	if err != nil {
		return 0, fmt.Errorf("ReadFile(%s): %w", path, err)
	}
	fields := strings.Fields(string(data))
	if len(fields) != 3 || fields[0] != "0" || fields[2] != "1" {
		return 0, fmt.Errorf("expected a single ID mapped to 0 in %s", path)
	}
	id, err := strconv.ParseUint(fields[1], 10, 32)
	if err != nil {
		return 0, fmt.Errorf("ParseUint(%s): %w", path, err)
	}
	return int(id), nil
}

// runSandboxSupervisor configures the firewalled network namespace and supervises pasta and crun.
func runSandboxSupervisor(ctx context.Context, executables tools.Tools, container tools.ContainerConfig, cmd []string, policy firewall.Firewall) error {
	netns, err := ns.NewNetNS()
	if err != nil {
		return fmt.Errorf("NewNetNS(sandbox): %w", err)
	}
	container.NetNS = netns
	if err := policy.Install(netns); err != nil {
		return err
	}
	// GID 0 here maps to the workload's original GID in its user namespace.
	if err := netns.SetPingGroupRange(0, 0); err != nil {
		if !errors.Is(err, unix.EROFS) {
			return err
		}
		// A nested launcher can inherit a read-only /proc/sys mount.
		slog.DebugContext(ctx, "cannot enable unprivileged ping sockets on read-only procfs")
	}
	return scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		pasta := tools.NewPasta(executables.Pasta, netns)
		s.SpawnBg(func() error { return pasta.Run(ctx) })
		if err := pasta.WaitForReady(ctx); err != nil {
			return err
		}
		stdio := utils.Some(tools.Stdio{Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr})
		crun := tools.Crun{Executable: executables.Crun}
		return workloadStatus(ctx, crun.Run(ctx, container, cmd, stdio))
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
