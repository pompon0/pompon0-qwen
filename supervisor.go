package main

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"

	"github.com/pompon0/pompon0-qwen/utils/ns"
)

// sandboxProcess runs the launcher executable in the setup user and mount namespaces.
func sandboxProcess(ctx context.Context, user ns.User, arguments []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "/proc/self/exe", arguments...)
	// crun needs namespace UID 0. Keep the same underlying host identity.
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: user.UID, Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: user.GID, Size: 1}},
	}
	return cmd
}

// sandboxSupervisor passes the caller's IDs ahead of the original launcher arguments.
func sandboxSupervisor(ctx context.Context, arguments []string) *exec.Cmd {
	user := ns.GetUser()
	prefix := []string{string(ModeSandbox), strconv.Itoa(user.UID), strconv.Itoa(user.GID)}
	return sandboxProcess(ctx, user, append(prefix, arguments...))
}

// startSandbox forwards the original arguments to the supervisor and waits for it.
func startSandbox(ctx context.Context, arguments []string) error {
	cmd := sandboxSupervisor(ctx, arguments)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	// Leave time for the supervisor to reap crun and run its cleanup command.
	cmd.WaitDelay = 40 * time.Second
	return cmd.Run()
}
