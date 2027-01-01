package containerinit

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"syscall"

	"github.com/containerd/containerd/v2/pkg/sys/reaper"
	"github.com/pompon0/pompon0-qwen/endpoint"
	"github.com/pompon0/pompon0-qwen/internal/entrypoint"
	"github.com/pompon0/pompon0-qwen/internal/process"
	"github.com/pompon0/pompon0-qwen/launcher/containerinit/config"
	"github.com/pompon0/pompon0-qwen/settings"
	"github.com/pompon0/pompon0-qwen/terminal"
	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/scope"
)

type container struct{}

var Entrypoint = entrypoint.Register(container{})

// Handle checks the sandbox before selecting a model and starting the harness.
func (container) Handle(ctx context.Context, request config.Request, _ []*os.File) (config.Response, []*os.File, error) {
	if err := request.Verify(); err != nil {
		return config.Response{}, nil, fmt.Errorf("Verify(container request): %w", err)
	}
	syscall.Umask(0o077)
	if os.Getpid() != 1 {
		return config.Response{}, nil, fmt.Errorf("container init requires PID 1")
	}
	session := request.Session
	selected := session.Selected
	var model string
	if err := process.RunInterruptible(ctx, func(ctx context.Context) error {
		if err := checkSandbox(ctx, session.Canary, session.LaunchDevpts, session.Policy); err != nil {
			return err
		}
		key := endpoint.APIKey(selected.APIKey.Or(""))
		var models []string
		var err error
		switch selected.Protocol {
		case endpoint.OpenAIChatCompletions, endpoint.OpenAIResponses:
			if models, err = endpoint.OpenAIModelsURL(selected.URL).ListModels(ctx, key); err != nil {
				return fmt.Errorf("ListModels(OpenAI): %w", err)
			}
		case endpoint.AnthropicMessages:
			if models, err = endpoint.AnthropicModelsURL(selected.URL).ListModels(ctx, key); err != nil {
				return fmt.Errorf("ListModels(Anthropic): %w", err)
			}
		default:
			return fmt.Errorf("unsupported protocol %q", selected.Protocol)
		}
		log.Printf("model endpoint returned %d models %q", len(models), models)
		if configured, ok := selected.Model.Get(); ok {
			if !slices.Contains(models, configured) {
				return fmt.Errorf("configured model %q is missing from the endpoint model list %q", configured, models)
			}
			model = configured
		} else {
			if len(models) == 0 {
				return errors.New("model endpoint returned no models to select")
			}
			model = models[0]
		}
		return nil
	}); err != nil {
		return config.Response{}, nil, err
	}

	var status int
	var err error
	switch selected.Harness {
	case settings.QwenCode:
		status, err = runQwen(ctx, request, model)
	case settings.ClaudeCode:
		status, err = runClaude(ctx, request, model)
	case settings.Codex:
		status, err = runCodex(ctx, request, model)
	default:
		return config.Response{}, nil, fmt.Errorf("unsupported harness %q", selected.Harness)
	}
	return config.Response{ExitCode: status}, nil, err
}

func probeStartup(ctx context.Context, path utils.AbsPath, args ...string) error {
	if err := process.RunInterruptible(ctx, func(ctx context.Context) error {
		cmd := exec.CommandContext(ctx, path.String(), args...)
		cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
		return cmd.Run()
	}); err != nil {
		return err
	}
	log.Printf("harness startup probe passed")
	return nil
}

// executeWorkload starts the configured command, forwards signals, and reaps children.
func executeWorkload(ctx context.Context, workload Workload, files terminal.Terminal, attributes syscall.SysProcAttr) (int, error) {
	// Subscribe before starting the child so an early exit still triggers a reap.
	childSignals := make(chan os.Signal, 1)
	signal.Notify(childSignals, syscall.SIGCHLD)
	defer signal.Stop(childSignals)
	signals := make(chan os.Signal, 16)
	signal.Notify(signals, syscall.SIGHUP, syscall.SIGINT, syscall.SIGQUIT,
		syscall.SIGTERM, syscall.SIGUSR1, syscall.SIGUSR2, syscall.SIGTSTP, syscall.SIGCONT)
	defer signal.Stop(signals)

	return scope.Run1(ctx, func(ctx context.Context, s scope.Scope) (int, error) {
		cmd := exec.CommandContext(ctx, workload.Args[0], workload.Args[1:]...)
		cmd.Env = append(cmd.Environ(), workload.Env...)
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
