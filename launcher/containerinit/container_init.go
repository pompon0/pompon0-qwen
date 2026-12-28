package containerinit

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
	"github.com/pompon0/pompon0-qwen/internal/entrypoint"
	"github.com/pompon0/pompon0-qwen/internal/process"
	"github.com/pompon0/pompon0-qwen/launcher/containerinit/config"
	"github.com/pompon0/pompon0-qwen/terminal"
	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/scope"
)

var Entrypoint = entrypoint.Register(container)

// container checks the sandbox before selecting a model and starting Qwen.
func container(ctx context.Context, request config.Request, _ []*os.File) (entrypoint.Response[struct{}], []*os.File, error) {
	if err := request.Verify(); err != nil {
		return entrypoint.Response[struct{}]{}, nil, fmt.Errorf("Verify(container request): %w", err)
	}
	status, err := run(ctx, request)
	return entrypoint.Response[struct{}]{ExitCode: status}, nil, err
}

func run(ctx context.Context, request config.Request) (int, error) {
	syscall.Umask(0o077)
	if os.Getpid() != 1 {
		return 0, fmt.Errorf("container init requires PID 1")
	}
	session := request.Session
	entryPoint := config.InstallPath.Join(session.EntryPoint)
	var workload []string
	if err := process.RunInterruptible(ctx, func(ctx context.Context) error {
		health, err := runHealthCheck(ctx, session)
		if err != nil {
			return err
		}
		selected := session.Selected
		model, configured := selected.Model.Get()
		if !configured {
			if len(health.models) == 0 {
				return errors.New("model endpoint returned no models to select")
			}
			model = health.models[0]
		}
		flags, err := qwenFlags(selected, model)
		if err != nil {
			return fmt.Errorf("qwenFlags(): %w", err)
		}
		log.Printf("Qwen model: %q", model)
		workload = append([]string{health.node.String(), entryPoint.String()}, flags...)
		return nil
	}); err != nil {
		return 0, err
	}
	return RunProcess(ctx, workload, request.DryRun)
}

// executeWorkload starts the configured command, forwards signals, and reaps children.
func executeWorkload(ctx context.Context, workload []string, files terminal.Terminal, attributes syscall.SysProcAttr, dryRun bool) (int, error) {
	if dryRun {
		return 0, nil
	}
	// Subscribe before starting the child so an early exit still triggers a reap.
	childSignals := make(chan os.Signal, 1)
	signal.Notify(childSignals, syscall.SIGCHLD)
	defer signal.Stop(childSignals)
	signals := make(chan os.Signal, 16)
	signal.Notify(signals, syscall.SIGHUP, syscall.SIGINT, syscall.SIGQUIT,
		syscall.SIGTERM, syscall.SIGUSR1, syscall.SIGUSR2, syscall.SIGTSTP, syscall.SIGCONT)
	defer signal.Stop(signals)

	return scope.Run1(ctx, func(ctx context.Context, s scope.Scope) (int, error) {
		cmd := exec.CommandContext(ctx, workload[0], workload[1:]...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = files[0], files[1], files[2]
		cmd.SysProcAttr = &attributes
		exits, err := reaper.Default.Start(cmd)
		if err != nil {
			return 0, fmt.Errorf("Start(workload): %w", err)
		}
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
		// Wait consumes the workload's status while the signal task reaps children.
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
