package main

import (
	"context"
	"fmt"
	"net/netip"
	"os"

	"github.com/pompon0/pompon0-qwen/filegen"
	"github.com/pompon0/pompon0-qwen/firewall"
	"github.com/pompon0/pompon0-qwen/tools"
	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/tcp"
)

// runSandbox resolves endpoint names before starting any workload.
// The launcher owns its /tmp run directory and removes it after
// supervision ends. The shared sandbox home at ~/.cache/qwen-box survives the run.
func runSandbox(ctx context.Context, invocation Args) error {
	user, err := sandboxUser()
	if err != nil {
		return err
	}
	config, err := discoverConfig(ctx, invocation.Localnet)
	if err != nil {
		return err
	}
	sandboxHomePath := config.sandboxHome()
	if sandboxHomePath.Overlap(config.Project) {
		return fmt.Errorf("sandbox home %s overlaps the project %s", sandboxHomePath, config.Project)
	}
	sandboxHome, err := sandboxHomePath.MkdirAll(0o700)
	if err != nil {
		return fmt.Errorf("MkdirAll(sandbox home): %w", err)
	}
	if sandboxHome.Overlap(config.Project) {
		return fmt.Errorf("sandbox home %s overlaps the project %s", sandboxHome, config.Project)
	}

	qwenInstallation, err := config.Tools.InstallNPMPackage(ctx, tools.NPMPackage{
		Name:    "@qwen-code/qwen-code",
		Bin:     "qwen",
		Version: invocation.Version,
	})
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
	if err := tools.PrepareQwenState(sandboxHome); err != nil {
		return err
	}
	if err := writeRunFiles(runDir, config.Home, user, invocation.Mode, config.Hosts); err != nil {
		return err
	}
	var cmd []string
	switch invocation.Mode {
	case ModeQwen:
		entryPoint := tools.QwenInstallPath.Join(qwenInstallation.EntryPoint)
		cmd = append([]string{config.Tools.Node.String(), entryPoint.String()}, invocation.Arguments...)
	case ModeHealthCheck:
		cmd = []string{sandboxLauncherPath.String(), string(ModeHealthCheckProbe), runDir.Join("host-canary").String(), qwenInstallation.EntryPoint}
	default:
		return fmt.Errorf("unknown sandbox mode %q", invocation.Mode)
	}
	policy := firewall.Firewall{Blocked: firewall.LocalPrefixes, Allowed: config.Localnet}
	return runSandboxContainer(ctx, *config, user, runDir, qwenInstallation.Directory, cmd, policy)
}

// writeRunFiles assembles the externally managed rootfs passed to crun; it
// does not build or extract a container image. It creates mount-point directories,
// /usr symlinks, and generated hosts/hostname/passwd/group and lookup files.
// crun overlays separate writable tmpfs mounts on /tmp and /run, so their contents do
// not live in this skeleton. The diagnostic host-canary stays outside rootfs.
func writeRunFiles(runDir, home utils.AbsPath, user tools.ContainerUser, mode Mode, hosts map[tcp.Host][]netip.Addr) error {
	root := runDir.Join("rootfs")
	// The mount skeleton provides mount points. Executables and libraries come
	// from read-only host mounts; project, cache, and shared Qwen state persist writes.
	for _, directory := range []string{"usr", "dev", "proc", "sys", "tmp", "run", tools.QwenInstallPath.String(), home.String()} {
		if _, err := root.Join(directory).MkdirAll(0o700); err != nil {
			return fmt.Errorf("MkdirAll(%s): %w", directory, err)
		}
	}
	for name, target := range map[string]string{"bin": "usr/bin", "sbin": "usr/bin", "lib": "usr/lib", "lib64": "usr/lib"} {
		if err := os.Symlink(target, root.Join(name).String()); err != nil {
			return fmt.Errorf("Symlink(%s): %w", name, err)
		}
	}
	params := filegen.Params{Root: root, Home: home, UID: user.UID, GID: user.GID, Hosts: hosts}
	if err := params.Generate(); err != nil {
		return err
	}
	if mode == ModeHealthCheck {
		if err := os.WriteFile(runDir.Join("host-canary").String(), nil, 0o600); err != nil {
			return fmt.Errorf("WriteFile(host-canary): %w", err)
		}
	}
	return nil
}
