package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"syscall"

	"github.com/containerd/containerd/v2/pkg/sys/reaper"
	"github.com/pompon0/pompon0-qwen/tools"
	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/scope"
	"golang.org/x/sys/unix"
)

// containerInitMount makes the launcher executable available as the container's init.
func containerInitMount() (tools.Mount, error) {
	executable, err := os.Executable()
	if err != nil {
		return tools.Mount{}, fmt.Errorf("Executable(): %w", err)
	}
	launcher, err := utils.NewAbsPath(executable)
	if err != nil {
		return tools.Mount{}, fmt.Errorf("NewAbsPath(launcher): %w", err)
	}
	return tools.Mount{Host: launcher}, nil
}

// containerInitCommand runs the mounted launcher as PID 1 with the workload as its child.
func containerInitCommand(mode Mode, workload []string) []string {
	return append([]string{sandboxLauncherPath.String(), string(mode)}, workload...)
}

// runContainerInit forwards signals, reaps orphaned children, and returns the workload's exit status.
func runContainerInit(ctx context.Context, mode Mode, workload []string) (int, error) {
	if os.Getpid() != 1 {
		return 0, fmt.Errorf("%s requires PID 1", mode)
	}
	if len(workload) == 0 {
		return 0, fmt.Errorf("%s requires a workload command", mode)
	}
	// Subscribe before starting the child so an early exit still triggers a reap.
	childSignals := make(chan os.Signal, 1)
	signal.Notify(childSignals, syscall.SIGCHLD)
	defer signal.Stop(childSignals)
	signals := make(chan os.Signal, 16)
	signal.Notify(signals, syscall.SIGHUP, syscall.SIGINT, syscall.SIGQUIT,
		syscall.SIGTERM, syscall.SIGUSR1, syscall.SIGUSR2, syscall.SIGWINCH, syscall.SIGTSTP, syscall.SIGCONT)
	defer signal.Stop(signals)

	if mode == ModeQwenInit {
		home, err := utils.UserHomeDir()
		if err != nil {
			return 0, err
		}
		if err := prepareQwenState(home); err != nil {
			return 0, err
		}
	}

	cmd := exec.CommandContext(ctx, workload[0], workload[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Give the child terminal input and terminal-generated signals when init
	// owns a controlling terminal. Keep its process group separate from init.
	stdin := int(os.Stdin.Fd())
	if foreground, err := unix.IoctlGetInt(stdin, unix.TIOCGPGRP); err == nil && foreground == unix.Getpgrp() {
		cmd.SysProcAttr.Foreground = true
		cmd.SysProcAttr.Ctty = stdin
	}

	exits, err := reaper.Default.Start(cmd)
	if err != nil {
		return 0, fmt.Errorf("Start(workload): %w", err)
	}
	return scope.Run1(ctx, func(ctx context.Context, s scope.Scope) (int, error) {
		s.SpawnBg(func() error {
			defer reaper.Default.Unsubscribe(exits)
			for {
				if _, err := utils.Recv(ctx, childSignals); err != nil {
					return utils.IgnoreCancel(err)
				}
				if err := reaper.Reap(); err != nil {
					return fmt.Errorf("Reap(workload children): %w", err)
				}
			}
		})
		s.SpawnBg(func() error {
			for {
				sig, err := utils.Recv(ctx, signals)
				if err != nil {
					return utils.IgnoreCancel(err)
				}
				if err := cmd.Process.Signal(sig); err != nil && !errors.Is(err, os.ErrProcessDone) {
					return fmt.Errorf("Signal(workload, %s): %w", sig, err)
				}
			}
		})
		// The reaper owns exit statuses. Its Wait consumes the workload's status
		// while the signal task handles SIGCHLD for all children.
		status, err := reaper.Default.Wait(cmd, exits)
		if err != nil {
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			return 0, fmt.Errorf("Wait(workload): %w", err)
		}
		return status, nil
	})
}
