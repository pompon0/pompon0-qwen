package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"time"

	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/scope"
)

// Pasta connects the prepared sandbox TAP to sockets in the caller's network namespace.
type Pasta struct {
	Executable utils.AbsPath
}

// Run manages pasta until cancellation and closes ready once networking is ready.
func (p Pasta) Run(ctx context.Context, networkNamespace utils.AbsPath, ready chan<- struct{}) (err error) {
	path, err := os.MkdirTemp("/tmp", "qwen-box-pasta-")
	if err != nil {
		return fmt.Errorf("MkdirTemp(pasta runtime): %w", err)
	}
	defer func() {
		if cleanupErr := os.RemoveAll(path); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("RemoveAll(pasta runtime): %w", cleanupErr))
		}
	}()
	directory, err := utils.NewAbsPath(path)
	if err != nil {
		return fmt.Errorf("NewAbsPath(pasta runtime): %w", err)
	}
	pidFile := directory.Join("pasta.pid")
	return scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error {
			cmd := p.command(ctx, networkNamespace, pidFile)
			cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
			err := cmd.Run()
			if ctx.Err() != nil {
				return nil
			}
			if err != nil {
				return fmt.Errorf("pasta(): %w", err)
			}
			return errors.New("pasta exited before the sandbox stopped")
		})
		startup, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if err := utils.WaitFor(startup, 20*time.Millisecond, func() bool {
			data, err := os.ReadFile(pidFile.String())
			return err == nil && len(data) > 0
		}); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("WaitFor(pasta readiness): %w", err)
		}
		close(ready)
		<-ctx.Done()
		return nil
	})
}

func (p Pasta) command(ctx context.Context, networkNamespace, pidFile utils.AbsPath) *exec.Cmd {
	return exec.CommandContext(ctx, p.Executable.String(),
		"--foreground", "--quiet", "--netns-only", "--netns", networkNamespace.String(), "--no-netns-quit",
		"--runas", "0:0", "--pid", pidFile.String(), "--config-net",
		// Distinct guest addresses keep explicitly allowed local endpoints reachable.
		"-a", "10.0.2.100", "-n", "24", "-g", "10.0.2.2",
		"-a", "fd00:2::100", "-g", "fd00:2::2", "--no-map-gw",
		"--dns", "none", "--search", "none", "-t", "none", "-u", "none", "-T", "none", "-U", "none")
}
