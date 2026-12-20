package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"embed"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/template"

	"github.com/pompon0/pompon0-qwen/tools"
	"golang.org/x/sys/unix"
)

type containerName string

type SandboxPlan struct {
	Podman       tools.Podman
	Name         containerName
	RunArguments []string
	Workload     []string
}

// Use distinct guest IPs so a localnet host address remains reachable.
// Override Podman's automatic DNS and host aliases with the guest's own addresses,
// which route locally, and suppress advertised resolvers and search domains.
const pastaNetwork = "--network=pasta:-a,10.0.2.100,-n,24,-g,10.0.2.2,-a,fd00:2::100,-g,fd00:2::2," +
	"--no-map-gw,--dns-forward,10.0.2.100,--map-guest-addr,fd00:2::100,--dns,none,--search,none," +
	"-t,none,-u,none,-T,none,-U,none"

//go:embed templates/*.tmpl
var sandboxTemplateFiles embed.FS

var sandboxTemplates = template.Must(template.ParseFS(sandboxTemplateFiles, "templates/*.tmpl"))

type sandboxFileData struct {
	Home  string
	UID   int
	GID   int
	Hosts map[string][]netip.Addr
}

// writeSandboxFile renders the template named for the destination's basename.
func writeSandboxFile(path string, data sandboxFileData) error {
	var content bytes.Buffer
	if err := sandboxTemplates.ExecuteTemplate(&content, filepath.Base(path)+".tmpl", data); err != nil {
		return fmt.Errorf("render %s: %w", path, err)
	}
	if err := os.WriteFile(path, content.Bytes(), 0o600); err != nil {
		return fmt.Errorf("WriteFile(%s): %w", path, err)
	}
	return nil
}

// runSandbox resolves endpoint names before starting any workload.
// The launcher owns its /tmp run directory and removes it after
// supervision ends; shared Qwen state and caches survive the run.
func runSandbox(ctx context.Context, invocation Args) error {
	config, err := discoverConfig(ctx, invocation.Localnet)
	if err != nil {
		return err
	}
	policy := NetworkPolicy{Blocked: localPrefixes, Allowed: config.Localnet}
	runDir, err := os.MkdirTemp("/tmp", "qwen-box-run-")
	if err != nil {
		return fmt.Errorf("MkdirTemp(): %w", err)
	}
	defer os.RemoveAll(runDir)
	npmCache, err := config.Tools.NPMCache(ctx, runDir)
	if err != nil {
		return err
	}
	sandboxHome, err := filepath.EvalSymlinks(config.sandboxHome())
	if err != nil {
		return fmt.Errorf("EvalSymlinks(sandbox home): %w", err)
	}
	if inside(npmCache, sandboxHome) || inside(sandboxHome, npmCache) ||
		inside(npmCache, config.Project) || inside(config.Project, npmCache) {
		return fmt.Errorf("host npm cache %s overlaps the writable sandbox home or workspace", npmCache)
	}
	qwenInstallation, err := config.Tools.PrepareQwen(ctx, invocation.Version, runDir, npmCache)
	if err != nil {
		return err
	}
	if err := tools.PrepareQwenState(config.sandboxHome()); err != nil {
		return err
	}
	if err := writeRunFiles(runDir, config.Home, invocation.Mode, config.Hosts); err != nil {
		return err
	}
	plan, err := buildSandbox(config, invocation, runDir, qwenInstallation)
	if err != nil {
		return err
	}
	return plan.Run(ctx, policy)
}

// buildSandbox assembles the Podman arguments and the workload to run after setup.
func buildSandbox(config Config, invocation Args, runDir, qwenInstallation string) (SandboxPlan, error) {
	name := containerName("qwen-box-" + strings.ToLower(rand.Text()))
	args := []string{
		"run", "--detach", "--rm", "--name", string(name), "--rootfs", "--read-only", "--cgroups=disabled",
		"--cap-drop=all", "--security-opt=no-new-privileges", "--security-opt=label=disable",
		// Keep the caller's nonzero identity so Linux permits a single-ID map
		// in a child user namespace without granting the workload capabilities.
		"--userns=keep-id", "--pid=private", "--ipc=private", "--uts=private",
		fmt.Sprintf("--sysctl=net.ipv4.ping_group_range=%d %d", os.Getgid(), os.Getgid()),
		pastaNetwork, "--device=/dev/net/tun:/dev/net/tun:rw", "--no-hosts", "--http-proxy=false", "--log-driver=none", "--init",
		"--tmpfs=/tmp:rw,nosuid,nodev", "--tmpfs=/run:rw,nosuid,nodev",
		"--workdir", config.WorkingDirectory,
	}
	type mountSpec struct {
		source, target string
		writable       bool
	}
	mounts := []mountSpec{
		{"/usr", "/usr", false},
		{qwenInstallation, tools.QwenInstallPath, false},
		{filepath.Join(runDir, "resolv.conf"), "/etc/resolv.conf", false},
		{config.sandboxHome(), config.Home, true},
		{config.Project, config.Project, true},
		// Protect repository metadata within the otherwise writable project.
		// A bind mount also supports the .git file used by worktrees/submodules.
		{filepath.Join(config.Project, ".git"), filepath.Join(config.Project, ".git"), false},
	}
	// Protect host configuration while leaving Qwen's sessions, logs, and
	// credentials writable in shared launcher-owned state.
	paths, err := tools.QwenConfigPaths(config.Home)
	if err != nil {
		return SandboxPlan{}, err
	}
	for _, path := range paths {
		mounts = append(mounts, mountSpec{path, path, false})
	}
	for _, mount := range mounts {
		args = append(args, "--mount", tools.BindMount(mount.source, mount.target, mount.writable))
	}
	// Share only the /etc inputs needed by host tools:
	//   - ssl/certs and ca-certificates provide host CA trust material for TLS.
	// Keep them read-only to protect lookup configuration and certificate trust.
	// Mounting all of /etc would also expose unrelated host configuration and
	// potentially secrets; read-only mounts do not prevent reads. DNS, hosts,
	// and user/group files are generated separately for the sandbox.
	for _, path := range []string{"/etc/ssl/certs", "/etc/ca-certificates"} {
		if _, err := os.Stat(path); err == nil {
			args = append(args, "--mount", tools.BindMount(path, path, false))
		} else if !os.IsNotExist(err) {
			return SandboxPlan{}, fmt.Errorf("Stat(%s): %w", path, err)
		}
	}
	environment := config.Environment()
	for _, key := range slices.Sorted(maps.Keys(environment)) {
		args = append(args, "--env", key+"="+environment[key])
	}
	// The trusted launcher installs the firewall before executing the workload.
	launcher, err := os.Executable()
	if err != nil {
		return SandboxPlan{}, fmt.Errorf("Executable(): %w", err)
	}
	args = append(args, "--mount", tools.BindMount(launcher, sandboxLauncherPath, false))
	var workload []string
	switch invocation.Mode {
	case ModeQwen:
		workload = config.Tools.QwenCommand(invocation.Arguments)
	case ModeHealthCheck:
		workload = []string{sandboxLauncherPath, string(ModeHealthCheckProbe), filepath.Join(runDir, "host-canary")}
	default:
		return SandboxPlan{}, fmt.Errorf("unknown sandbox mode %q", invocation.Mode)
	}
	// Start only a trusted idle process. Qwen is executed after firewall setup,
	// with the container's empty capability set rather than setup's privileges.
	// sleep infinity is the container's main command (under --init), keeping it
	// alive independently of Qwen. Qwen's lifetime is shorter than the container's:
	// the supervisor installs the firewall before starting Qwen via podman exec,
	// then removes the container after Qwen exits.
	args = append(args, "--", filepath.Join(runDir, "rootfs"), "/usr/bin/sleep", "infinity")
	podman := tools.NewPodman(config.Tools.Podman, filepath.Join(runDir, "podman"), config.sandboxHome())
	return SandboxPlan{Podman: podman, Name: name, RunArguments: args, Workload: workload}, nil
}

// writeRunFiles assembles the externally managed rootfs passed to Podman; it
// does not build or extract a container image. It creates mount-point directories,
// /usr symlinks, and generated hosts/hostname/passwd/group and lookup files.
// Podman overlays separate writable tmpfs mounts on /tmp and /run, so their contents do
// not live in this skeleton. The diagnostic host-canary stays outside rootfs.
func writeRunFiles(runDir, home string, mode Mode, hosts map[string][]netip.Addr) error {
	root := filepath.Join(runDir, "rootfs")
	// This is a mount skeleton, not an OS image. Executables and libraries come
	// from read-only host mounts; project, cache, and shared Qwen state persist writes.
	for _, directory := range []string{"usr", "etc", "dev", "proc", "sys", "tmp", "run", tools.QwenInstallPath, home} {
		if err := os.MkdirAll(filepath.Join(root, directory), 0o700); err != nil {
			return fmt.Errorf("MkdirAll(%s): %w", directory, err)
		}
	}
	for name, target := range map[string]string{"bin": "usr/bin", "sbin": "usr/bin", "lib": "usr/lib", "lib64": "usr/lib"} {
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			return fmt.Errorf("Symlink(%s): %w", name, err)
		}
	}
	data := sandboxFileData{Home: home, UID: os.Getuid(), GID: os.Getgid(), Hosts: hosts}
	for _, name := range []string{"hosts", "passwd", "group", "hostname"} {
		if err := writeSandboxFile(filepath.Join(root, "etc", name), data); err != nil {
			return err
		}
	}
	if err := writeSandboxFile(filepath.Join(runDir, "resolv.conf"), data); err != nil {
		return err
	}
	if mode == ModeHealthCheck {
		if err := os.WriteFile(filepath.Join(runDir, "host-canary"), nil, 0o600); err != nil {
			return fmt.Errorf("WriteFile(host-canary): %w", err)
		}
	}
	return nil
}

// interactiveArguments requests a TTY only when both stdin and stdout are terminals.
func interactiveArguments() []string {
	args := []string{"--interactive"}
	if _, err := unix.IoctlGetTermios(int(os.Stdin.Fd()), unix.TCGETS); err == nil {
		if _, err := unix.IoctlGetTermios(int(os.Stdout.Fd()), unix.TCGETS); err == nil {
			args = append(args, "--tty")
		}
	}
	return args
}
