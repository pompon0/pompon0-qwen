package sandbox

import (
	"context"
	"fmt"
	"os"

	"github.com/pompon0/pompon0-qwen/rootfs"
	"github.com/pompon0/pompon0-qwen/tools"
	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/ns"
	"github.com/pompon0/pompon0-qwen/utils/scope"
)

// Run prepares the container, applies the firewall, and reaps the workload before cleanup.
// It starts cmd as supplied and removes its /tmp run directory after supervision ends.
// The shared home at ~/.cache/qwen-box survives the run.
func (config *Config) Run(ctx context.Context, cmd []string, stdio utils.Option[tools.Stdio]) error {
	mounts, err := config.mounts()
	if err != nil {
		return err
	}
	directory, err := os.MkdirTemp("/tmp", "qwen-box-run-")
	if err != nil {
		return fmt.Errorf("MkdirTemp(): %w", err)
	}
	defer os.RemoveAll(directory)
	runDir, err := utils.NewAbsPath(directory)
	if err != nil {
		return fmt.Errorf("NewAbsPath(sandbox run directory): %w", err)
	}
	params := rootfs.Params{
		Root:  runDir.Join("rootfs"),
		Home:  config.Host.Home(),
		UID:   config.User.UID,
		GID:   config.User.GID,
		Hosts: config.EtcHosts,
	}
	if err := params.Generate(); err != nil {
		return err
	}
	netns, err := ns.NewNetNS()
	if err != nil {
		return fmt.Errorf("NewNetNS(): %w", err)
	}
	if err := config.Firewall.Install(ctx, netns); err != nil {
		return err
	}
	container := tools.ContainerConfig{
		Name:             "qwen-box", // crun in private state, so no need to randomize name.
		User:             config.User,
		RootFS:           params.Root,
		WorkingDirectory: config.Host.WD(),
		Environment:      config.Environment(),
		Mounts:           mounts,
		ExtraFiles:       config.ExtraFiles,
		NetNS:            netns,
	}
	return scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		pasta := tools.NewPasta(config.Host.Tools().Pasta, netns)
		s.SpawnBg(func() error { return pasta.Run(ctx) })
		if err := pasta.WaitForReady(ctx); err != nil {
			return err
		}
		crun := tools.Crun{Executable: config.Host.Tools().Crun}
		return crun.Run(ctx, container, cmd, stdio)
	})
}
