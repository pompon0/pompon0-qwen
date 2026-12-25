package main

import (
	"context"
	"fmt"
	"math"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/pompon0/pompon0-qwen/crun"
	"github.com/pompon0/pompon0-qwen/host"
	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/ns"
)

// workspaceMounts prepares the persistent home and Qwen state at ~/.cache/qwen-box
// and mounts the home alongside the project. The shared home survives the run.
func workspaceMounts(config *host.Config, extra map[utils.AbsPath]crun.Mount) (map[utils.AbsPath]crun.Mount, error) {
	home, project := config.Home(), config.Project()
	sandboxHome := home.Join(".cache/qwen-box")
	if sandboxHome.Overlap(project) {
		return nil, fmt.Errorf("sandbox home %s overlaps the project %s", sandboxHome, project)
	}
	resolvedHome, err := sandboxHome.MkdirAll(0o700)
	if err != nil {
		return nil, fmt.Errorf("MkdirAll(sandbox home): %w", err)
	}
	if resolvedHome.Overlap(project) {
		return nil, fmt.Errorf("sandbox home %s overlaps the project %s", resolvedHome, project)
	}
	// Protect repository metadata within the otherwise writable project.
	// A bind mount also supports the .git file used by worktrees/submodules.
	gitPath := config.ProjectGit()
	mounts := map[utils.AbsPath]crun.Mount{
		home:    {Host: utils.Some(resolvedHome), Writable: true},
		project: {Host: utils.Some(project), Writable: true},
		gitPath: {Host: utils.Some(gitPath)},
	}
	for target, mount := range extra {
		if _, exists := mounts[target]; exists {
			return nil, fmt.Errorf("duplicate mount destination %q", target)
		}
		mounts[target] = mount
	}
	if err := prepareQwenState(resolvedHome); err != nil {
		return nil, fmt.Errorf("prepareQwenState(%s): %w", resolvedHome, err)
	}
	return mounts, nil
}

// sandboxProcess runs the launcher executable in the setup user and mount namespaces.
func sandboxProcess(ctx context.Context, user ns.User, arguments []string) (*exec.Cmd, error) {
	attrs, err := rootNamespaceAttrs(user, syscall.CLONE_NEWUSER|syscall.CLONE_NEWNS)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, "/proc/self/exe", arguments...)
	cmd.SysProcAttr = attrs
	return cmd, nil
}

// rootNamespaceAttrs maps the caller's IDs to zero, as required by crun.
func rootNamespaceAttrs(user ns.User, flags uintptr) (*syscall.SysProcAttr, error) {
	if err := user.Verify(); err != nil {
		return nil, fmt.Errorf("Verify(namespace user): %w", err)
	}
	// Go writes SysProcIDMap.HostID as signed decimal, so guard the int conversion.
	if uint64(user.UID) > math.MaxInt {
		return nil, fmt.Errorf("UID %d exceeds Go's int range for namespace mappings", user.UID)
	}
	if uint64(user.GID) > math.MaxInt {
		return nil, fmt.Errorf("GID %d exceeds Go's int range for namespace mappings", user.GID)
	}
	return &syscall.SysProcAttr{
		Cloneflags:  flags,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: int(user.UID), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: int(user.GID), Size: 1}},
	}, nil
}

// sandboxSupervisor passes the caller's IDs and arguments as JSON on FD 3.
func sandboxSupervisor(ctx context.Context, arguments []string) (*exec.Cmd, *os.File, error) {
	user := ns.GetUser()
	cmd, err := sandboxProcess(ctx, user, []string{internalCommand})
	if err != nil {
		return nil, nil, err
	}
	request := cmdInternal{Launcher: utils.Some(cmdLauncher{User: user, Arguments: mapSlice(arguments, func(arg string) commandArg { return commandArg(arg) })})}
	input, err := openInternalRequest(request)
	if err != nil {
		return nil, nil, err
	}
	cmd.ExtraFiles = []*os.File{input}
	return cmd, input, nil
}

// startSandbox forwards the original arguments to the supervisor and waits for it.
func startSandbox(ctx context.Context, arguments []string) error {
	cmd, input, err := sandboxSupervisor(ctx, arguments)
	if err != nil {
		return err
	}
	defer input.Close()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	// Leave time for the supervisor to reap crun and run its cleanup command.
	cmd.WaitDelay = 40 * time.Second
	return cmd.Run()
}
