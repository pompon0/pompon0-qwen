// Package sandbox prepares and runs rootless containers.
package sandbox

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"path/filepath"

	"github.com/pompon0/pompon0-qwen/firewall"
	"github.com/pompon0/pompon0-qwen/sandbox/rootfs"
	"github.com/pompon0/pompon0-qwen/tools"
	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/ns"
	"github.com/pompon0/pompon0-qwen/utils/scope"
	"github.com/pompon0/pompon0-qwen/utils/tcp"
)

// Config holds the sandbox identity, network policy, host paths, and tools.
type Config struct {
	Home             utils.AbsPath // Home directory inside the container.
	WorkingDirectory utils.AbsPath // Initial working directory inside the container.
	HostTools        tools.Tools   // Host executables used to run the sandbox.
	User             ns.User
	Firewall         firewall.Firewall
	EtcHosts         map[tcp.Host][]netip.Addr     // Resolved endpoints for the sandbox hosts file.
	ExtraMounts      map[utils.AbsPath]tools.Mount // Additional rootfs entries keyed by container path.
	ExtraFiles       []*os.File                    // Caller-owned files inherited by the container starting at FD 3.
}

// Run prepares the container, applies the firewall, and reaps the workload before cleanup.
// It starts cmd as supplied and waits for crun and pasta to clean up.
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

	params := rootfs.Params{
		Home:  config.Home,
		User:  config.User,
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
	// Executables and libraries come from read-only host mounts. Writes to the
	// project, cache, and shared Qwen state persist.
	container := tools.ContainerConfig{
		Name:             "qwen-box", // crun in private state, so no need to randomize name.
		User:             config.User,
		Mounts:           mounts,
		WorkingDirectory: config.WorkingDirectory,
		Environment:      config.Environment(),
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

// mounts builds the rootfs entry table and rejects duplicate destinations.
func (c *Config) mounts(static map[utils.AbsPath]tools.Mount) (map[utils.AbsPath]tools.Mount, error) {
	mounts := make(map[utils.AbsPath]tools.Mount, len(static)+len(c.ExtraMounts))
	maps.Copy(mounts, static)
	for target, mount := range c.ExtraMounts {
		if !filepath.IsAbs(target.String()) {
			return nil, fmt.Errorf("extra mount destination %q must be absolute", target)
		}
		target = utils.AbsPath(filepath.Clean(target.String()))
		if _, exists := mounts[target]; exists {
			return nil, fmt.Errorf("duplicate mount destination %q", target)
		}
		mounts[target] = mount
	}

	return mounts, nil
}

// Environment sets the container's HOME and inherits TERM, defaulting to xterm-256color.
func (c *Config) Environment() map[string]string {
	term, ok := os.LookupEnv("TERM")
	if !ok {
		term = "xterm-256color"
	}
	return map[string]string{
		"HOME":    c.Home.String(),
		"USER":    "qwen",
		"LOGNAME": "qwen",
		"PATH":    "/usr/bin",
		"LANG":    "C.UTF-8",
		"TERM":    term,
		"TMPDIR":  "/tmp",
	}
}
