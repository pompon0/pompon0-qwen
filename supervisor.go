package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

const shutdownTimeout = 3 * time.Second

// Run starts the sandbox workload after installing its network policy.
func (plan SandboxPlan) Run(ctx context.Context, policy NetworkPolicy) error {
	if err := plan.Podman.Prepare(); err != nil {
		return err
	}
	// Verify that podman supports rootless mode.
	rootless, err := plan.Podman.Run(ctx, strings.NewReader(""), "info", "--format", "{{.Host.Security.Rootless}}")
	if err != nil {
		return err
	}
	if rootless != "true" {
		return errors.New("Podman must use a local rootless engine")
	}
	return plan.runContainer(ctx, policy)
}

// runContainer starts the container, applies the firewall, and reaps the workload before cleanup.
func (plan SandboxPlan) runContainer(ctx context.Context, policy NetworkPolicy) (err error) {
	// Cleanup also covers partial create/setup failures. Killing an attached
	// Podman CLI alone does not guarantee that its container has stopped.
	defer func() {
		// Cleanup must outlive cancellation.
		if _, cleanupErr := plan.Podman.Run(context.WithoutCancel(ctx), strings.NewReader(""), "rm", "--force", "--ignore", "--time", "3", string(plan.Name)); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("remove sandbox container: %w", cleanupErr))
		}
	}()
	// Spawn the rootless pod.
	if _, err := plan.Podman.Run(ctx, strings.NewReader(""), plan.RunArguments...); err != nil {
		return err
	}
	// Only the trusted setup process needs privileges inside the container.
	if err := plan.installFirewall(ctx, policy); err != nil {
		return err
	}
	args := append([]string{"exec"}, interactiveArguments()...)
	args = append(args, string(plan.Name))
	args = append(args, plan.Workload...)
	cmd := plan.Podman.Command(ctx, args...)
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
func (plan SandboxPlan) installFirewall(ctx context.Context, policy NetworkPolicy) error {
	var input bytes.Buffer
	if err := json.NewEncoder(&input).Encode(policy); err != nil {
		return fmt.Errorf("encode firewall policy: %w", err)
	}
	// The rootless Podman user namespace can administer the container's
	// network namespace even when keep-id leaves UID 0 unmapped inside it.
	pid, err := plan.Podman.Run(ctx, strings.NewReader(""), "inspect", "--format", "{{.State.Pid}}", string(plan.Name))
	if err != nil {
		return err
	}
	if _, err := parseContainerPID(pid); err != nil {
		return err
	}
	launcher, err := os.Executable()
	if err != nil {
		return fmt.Errorf("Executable(): %w", err)
	}
	if _, err := plan.Podman.Run(ctx, &input, "unshare", launcher, string(ModeNetworkSetup), pid); err != nil {
		return fmt.Errorf("network setup: %w", err)
	}
	return nil
}
