package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"syscall"

	"github.com/containerd/containerd/v2/pkg/sys/reaper"
	"github.com/pompon0/pompon0-qwen/crun"
	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/scope"
	"golang.org/x/sys/unix"
)

// runContainerCommand checks the sandbox before selecting a model and starting Qwen.
func runContainerCommand(ctx context.Context, request cmdContainer) (int, error) {
	session := request.Session
	entryPoint := qwenInstallPath.Join(session.EntryPoint)
	var workload []string
	if err := runInterruptible(ctx, func(ctx context.Context) error {
		health, err := runHealthCheck(ctx, session)
		if err != nil {
			return err
		}
		selected := *session.Selected
		if !selected.Model.IsPresent() {
			if len(health.models) == 0 {
				return errors.New("model endpoint returned no models to select")
			}
			selected.Model = utils.Some(health.models[0])
			log.Printf("selected model %q", health.models[0])
		}
		flags, err := qwenFlags(&selected)
		if err != nil {
			return fmt.Errorf("qwenFlags(): %w", err)
		}
		workload = append([]string{health.node.String(), entryPoint.String()}, flags...)
		return nil
	}); err != nil {
		return 0, err
	}
	if request.DryRun {
		return 0, nil
	}
	return runContainerInit(ctx, workload)
}

// containerInitMount makes the launcher executable available as the container's init.
func containerInitMount() (crun.Mount, error) {
	executable, err := os.Executable()
	if err != nil {
		return crun.Mount{}, fmt.Errorf("Executable(): %w", err)
	}
	launcher, err := utils.ResolveAbsPath(executable)
	if err != nil {
		return crun.Mount{}, fmt.Errorf("ResolveAbsPath(launcher): %w", err)
	}
	return crun.Mount{Host: utils.Some(launcher)}, nil
}

// runContainerInit forwards signals, reaps orphaned children, and returns the workload's exit status.
func runContainerInit(ctx context.Context, workload []string) (int, error) {
	// Subscribe before starting the child so an early exit still triggers a reap.
	childSignals := make(chan os.Signal, 1)
	signal.Notify(childSignals, syscall.SIGCHLD)
	defer signal.Stop(childSignals)
	signals := make(chan os.Signal, 16)
	signal.Notify(signals, syscall.SIGHUP, syscall.SIGINT, syscall.SIGQUIT,
		syscall.SIGTERM, syscall.SIGUSR1, syscall.SIGUSR2, syscall.SIGWINCH, syscall.SIGTSTP, syscall.SIGCONT)
	defer signal.Stop(signals)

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
