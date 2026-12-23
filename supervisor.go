package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/pompon0/pompon0-qwen/tools"
	"github.com/pompon0/pompon0-qwen/utils"
)

const shutdownTimeout = 3 * time.Second

// runSandboxContainer configures the container, applies the firewall, and reaps the workload before cleanup.
func runSandboxContainer(ctx context.Context, config Config, runDir, qwenInstallation utils.AbsPath, workload []string, policy NetworkPolicy) (err error) {
	name := tools.ContainerName("qwen-box-" + strings.ToLower(rand.Text()))
	mounts := map[utils.AbsPath]tools.Mount{
		config.Home:    {Source: config.sandboxHome(), Writable: true},
		config.Project: {Source: config.Project, Writable: true},
	}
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
		RootFS:           runDir.Join("rootfs"),
		WorkingDirectory: config.WorkingDirectory,
		Environment:      config.Environment(),
		Mounts:           mounts,
	}
	podman := tools.Podman{Executable: config.Tools.Podman, RuntimeDirectory: runDir.Join("podman")}
	if err := podman.Prepare(); err != nil {
		return err
	}
	// Verify that podman supports rootless mode.
	rootless, err := podman.Run(ctx, strings.NewReader(""), "info", "--format", "{{.Host.Security.Rootless}}")
	if err != nil {
		return err
	}
	if rootless != "true" {
		return errors.New("Podman must use a local rootless engine")
	}
	// Cleanup also covers partial create/setup failures. Killing an attached
	// Podman CLI alone does not guarantee that its container has stopped.
	defer func() {
		// Cleanup must outlive cancellation.
		if _, cleanupErr := podman.Run(context.WithoutCancel(ctx), strings.NewReader(""), "rm", "--force", "--ignore", "--time", "3", string(container.Name)); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("remove sandbox container: %w", cleanupErr))
		}
	}()
	// Start only the trusted idle process. Qwen starts after firewall setup
	// with the container's empty capability set.
	if err := podman.StartSandbox(ctx, container); err != nil {
		return err
	}
	// Only the trusted setup process needs privileges inside the container.
	if err := installFirewall(ctx, podman, container.Name, launcher, policy); err != nil {
		return err
	}
	args := append([]string{"exec"}, interactiveArguments()...)
	args = append(args, string(container.Name))
	args = append(args, workload...)
	cmd := podman.Command(ctx, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	// Allow graceful shutdown on cancellation, then force termination after the
	// grace period. Run waits for the CLI to be reaped before container cleanup.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = shutdownTimeout
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Normalize at the process boundary so callers need no knowledge of
		// exec.ExitError or the kernel's separate signal termination status.
		if exited, ok := errors.AsType[*exec.ExitError](err); ok {
			if status, ok := exited.Sys().(syscall.WaitStatus); ok && status.Signaled() {
				return codeError(128 + int(status.Signal()))
			}
			return codeError(exited.ExitCode())
		}
		return fmt.Errorf("run Podman workload: %w", err)
	}
	return nil
}

// installFirewall passes the policy to the trusted setup command in Podman's rootless user namespace.
func installFirewall(ctx context.Context, podman tools.Podman, containerName tools.ContainerName, launcher utils.AbsPath, policy NetworkPolicy) error {
	var input bytes.Buffer
	if err := json.NewEncoder(&input).Encode(policy); err != nil {
		return fmt.Errorf("encode firewall policy: %w", err)
	}
	// The rootless Podman user namespace can administer the container's
	// network namespace even when keep-id leaves UID 0 unmapped inside it.
	pid, err := podman.Run(ctx, strings.NewReader(""), "inspect", "--format", "{{.State.Pid}}", string(containerName))
	if err != nil {
		return err
	}
	if _, err := parseContainerPID(pid); err != nil {
		return err
	}
	if _, err := podman.Run(ctx, &input, "unshare", launcher.String(), string(ModeNetworkSetup), pid); err != nil {
		return fmt.Errorf("network setup: %w", err)
	}
	return nil
}
