package launcher

import (
	"context"
	"fmt"
	"os"
	"syscall"

	"github.com/pompon0/pompon0-qwen/internal/entrypoint"
	"github.com/pompon0/pompon0-qwen/internal/process"
	initconfig "github.com/pompon0/pompon0-qwen/launcher/containerinit/config"
	"github.com/pompon0/pompon0-qwen/launcher/request"
)

type launcher struct{}

var Entrypoint = entrypoint.Register(launcher{})

func (launcher) Handle(ctx context.Context, launch request.Launch, _ []*os.File) (initconfig.Response, []*os.File, error) {
	var response initconfig.Response
	if err := launch.Verify(); err != nil {
		return response, nil, fmt.Errorf("Verify(launcher request): %w", err)
	}
	syscall.Umask(0o077)
	err := process.RunInterruptible(ctx, func(ctx context.Context) error {
		var err error
		response, err = run(ctx, launch)
		return err
	})
	return response, nil, err
}
