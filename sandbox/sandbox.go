// Package sandbox prepares and runs rootless containers.
package sandbox

import (
	"context"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"path/filepath"

	"github.com/pompon0/pompon0-qwen/crun"
	"github.com/pompon0/pompon0-qwen/firewall"
	"github.com/pompon0/pompon0-qwen/internal/entrypoint"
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
	Username         ns.Username
	Firewall         utils.Option[firewall.Firewall] // Unset leaves only loopback and skips pasta.
	EtcHosts         map[tcp.Host][]netip.Addr       // Resolved endpoints for the sandbox hosts file.
	ExtraMounts      map[utils.AbsPath]crun.Mount    // Additional rootfs entries keyed by container path.
	Files            []*os.File
}

// Run prepares the container, applies the firewall, and reaps the workload before cleanup.
// It starts cmd as supplied and waits for crun and pasta to clean up.
func (config *Config) Run(ctx context.Context, cmd []string) error {
	return config.run(ctx, cmd, (*crun.CrunConfig).Run)
}

// RunEntrypoint prepares a sandbox and runs the supplied entry point inside it.
func (config *Config) RunEntrypoint(ctx context.Context, cmd []string, call entrypoint.Call) error {
	return config.run(ctx, cmd, func(container *crun.CrunConfig, ctx context.Context) error {
		return container.RunEntrypoint(ctx, call)
	})
}

func (config *Config) run(ctx context.Context, cmd []string, run func(*crun.CrunConfig, context.Context) error) error {
	policy, connected := config.Firewall.Get()
	params := rootfs.Params{
		Home:     config.Home,
		User:     config.User,
		Username: config.Username,
		Hosts:    config.EtcHosts,
	}
	if connected {
		params.PublicDNS = []netip.Addr{
			netip.MustParseAddr("1.1.1.1"),
			netip.MustParseAddr("2606:4700:4700::1111"),
		}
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
	// Executables and libraries come from read-only host mounts. Writes to the
	// project, cache, and shared harness state persist.
	container := &crun.CrunConfig{
		Crun:             config.HostTools.Crun,
		Cmd:              cmd,
		User:             config.User,
		Mounts:           mounts,
		WorkingDirectory: config.WorkingDirectory,
		Environment:      config.Environment(),
		Files:            config.Files,
		NetNS:            netns,
	}
	if !connected {
		return run(container, ctx)
	}
	if err := policy.Install(netns); err != nil {
		return err
	}
	return scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		pasta := tools.NewPasta(config.HostTools.Pasta, netns)
		s.SpawnBg(func() error { return pasta.Run(ctx) })
		if err := pasta.WaitForReady(ctx); err != nil {
			return err
		}
		return run(container, ctx)
	})
}

// mounts builds the rootfs entry table and rejects duplicate destinations.
func (c *Config) mounts(static map[utils.AbsPath]crun.Mount) (map[utils.AbsPath]crun.Mount, error) {
	mounts := make(map[utils.AbsPath]crun.Mount, len(static)+len(c.ExtraMounts))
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

// Environment sets the container's account variables and inherits TERM, defaulting to xterm-256color.
func (c *Config) Environment() map[string]string {
	term, ok := os.LookupEnv("TERM")
	if !ok {
		term = "xterm-256color"
	}
	return map[string]string{
		"HOME":    c.Home.String(),
		"USER":    string(c.Username),
		"LOGNAME": string(c.Username),
		"PATH":    "/usr/bin",
		"LANG":    "C.UTF-8",
		"TERM":    term,
		"TMPDIR":  "/tmp",
	}
}
