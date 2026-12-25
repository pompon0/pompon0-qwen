package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/pompon0/pompon0-qwen/sandbox/rootfs"
	"github.com/pompon0/pompon0-qwen/tools"
	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/ns"
	"github.com/pompon0/pompon0-qwen/utils/scope"
)

// Run prepares the container, applies the firewall, and reaps the workload before cleanup.
// It starts cmd as supplied and removes its /tmp run directory after supervision ends.
func (config *Config) Run(ctx context.Context, cmd []string, stdio utils.Option[tools.Stdio]) error {
	if uid := os.Geteuid(); uid != 0 {
		return fmt.Errorf("sandbox supervisor requires effective UID 0 in the setup user namespace, got %d", uid)
	}
	if config.User.UID == 0 {
		return errors.New("run as your ordinary host user, without sudo")
	}
	if err := config.User.Verify(); err != nil {
		return fmt.Errorf("Verify(sandbox user): %w", err)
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
		Home:  config.Home,
		UID:   config.User.UID,
		GID:   config.User.GID,
		Hosts: config.EtcHosts,
	}
	staticMounts, err := params.Generate()
	if err != nil {
		return err
	}
	mounts, err := config.mounts(staticMounts)
	if err != nil {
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
		WorkingDirectory: config.WorkingDirectory,
		Environment:      config.Environment(),
		Mounts:           mounts,
		ExtraFiles:       config.ExtraFiles,
		NetNS:            netns,
	}
	return scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		pasta := tools.NewPasta(config.HostTools.Pasta, netns)
		s.SpawnBg(func() error { return pasta.Run(ctx) })
		if err := pasta.WaitForReady(ctx); err != nil {
			return err
		}
		crun := tools.Crun{Executable: config.HostTools.Crun}
		return crun.Run(ctx, container, cmd, stdio)
	})
}
