package launcher

import (
	"context"
	"fmt"
	"os"
	"syscall"

	"github.com/pompon0/pompon0-qwen/internal/entrypoint"
	"github.com/pompon0/pompon0-qwen/internal/process"
	"github.com/pompon0/pompon0-qwen/launcher/request"
)

var Entrypoint = entrypoint.Register(launcher)

func launcher(ctx context.Context, launch request.Launch, _ []*os.File) (entrypoint.Response[struct{}], []*os.File, error) {
	if err := launch.Verify(); err != nil {
		return entrypoint.Response[struct{}]{}, nil, fmt.Errorf("Verify(launcher request): %w", err)
	}
	syscall.Umask(0o077)
	return entrypoint.Response[struct{}]{}, nil, process.RunInterruptible(ctx, func(ctx context.Context) error {
		return run(ctx, launch)
	})
}
