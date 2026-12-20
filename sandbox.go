package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"embed"
	"encoding/csv"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/template"

	"golang.org/x/sys/unix"
)

type containerName string

type SandboxPlan struct {
	PodmanDirectory string
	Name            containerName
	RunArguments    []string
	Workload        []string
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
	Hosts hostEntries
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
	policy := newNetworkPolicy(config.Localnet)
	runDir, err := os.MkdirTemp("/tmp", "qwen-box-run-")
	if err != nil {
		return fmt.Errorf("MkdirTemp(): %w", err)
	}
	defer os.RemoveAll(runDir)
	if err := prepareQwenState(config.Home, config.stateDir()); err != nil {
		return err
	}
	if err := writeRunFiles(runDir, config.Home, invocation.Mode, config.Hosts); err != nil {
		return err
	}
	plan, err := buildSandbox(config, invocation, runDir)
	if err != nil {
		return err
	}
	return plan.Run(ctx, config.Tools, policy)
}

// buildSandbox assembles the Podman arguments and the workload to run after setup.
func buildSandbox(config Config, invocation Args, runDir string) (SandboxPlan, error) {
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
		{filepath.Join(runDir, "resolv.conf"), "/etc/resolv.conf", false},
		{config.Project, config.Project, true},
		// Give every tool a shared launcher-only cache at the conventional path.
		{config.cacheDir(), filepath.Join(config.Home, ".cache"), true},
		{config.stateDir(), filepath.Join(config.Home, ".qwen"), true},
		// Protect repository metadata within the otherwise writable project.
		// A bind mount also supports the .git file used by worktrees/submodules.
		{filepath.Join(config.Project, ".git"), filepath.Join(config.Project, ".git"), false},
	}
	// Protect host configuration while leaving Qwen's sessions, logs, and
	// refreshed credential copies writable in shared launcher-owned state.
	for _, name := range qwenSharedConfiguration {
		path := filepath.Join(config.Home, ".qwen", name)
		if info, err := os.Lstat(path); err == nil {
			if !info.Mode().IsRegular() && !info.IsDir() {
				return SandboxPlan{}, fmt.Errorf("Qwen configuration %s must be a regular file or directory", path)
			}
			mounts = append(mounts, mountSpec{path, path, false})
		} else if !os.IsNotExist(err) {
			return SandboxPlan{}, fmt.Errorf("Lstat(Qwen configuration): %w", err)
		}
	}
	for _, mount := range mounts {
		args = append(args, "--mount", bindMount(mount.source, mount.target, mount.writable))
	}
	// Share only the /etc inputs needed by host tools:
	//   - ssl/certs and ca-certificates provide host CA trust material for TLS.
	// Keep them read-only to protect lookup configuration and certificate trust.
	// Mounting all of /etc would also expose unrelated host configuration and
	// potentially secrets; read-only mounts do not prevent reads. DNS, hosts,
	// and user/group files are generated separately for the sandbox.
	for _, path := range []string{"/etc/ssl/certs", "/etc/ca-certificates"} {
		if _, err := os.Stat(path); err == nil {
			args = append(args, "--mount", bindMount(path, path, false))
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
	args = append(args, "--mount", bindMount(launcher, sandboxLauncherPath, false))
	var workload []string
	switch invocation.Mode {
	case ModeQwen:
		workload = config.Tools.qwenCommand(invocation.Version, invocation.Arguments)
	case ModeHealthCheck:
		workload = []string{sandboxLauncherPath, string(ModeHealthCheckProbe), "--qwen-version", invocation.Version.String(), filepath.Join(runDir, "host-canary")}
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
	return SandboxPlan{PodmanDirectory: filepath.Join(runDir, "podman"), Name: name, RunArguments: args, Workload: workload}, nil
}

// bindMount encodes a single Podman bind mount as CSV so paths may contain commas.
func bindMount(source, target string, writable bool) string {
	var output strings.Builder
	writer := csv.NewWriter(&output)
	fields := []string{"type=bind", "src=" + source, "dst=" + target}
	if !writable {
		fields = append(fields, "ro=true")
	}
	// strings.Builder writes cannot fail. CSV preserves paths with commas/quotes.
	_ = writer.Write(fields)
	writer.Flush()
	return strings.TrimSuffix(output.String(), "\n")
}

// writeRunFiles assembles the externally managed rootfs passed to Podman; it
// does not build or extract a container image. It creates mount-point directories,
// /usr symlinks, and generated hosts/hostname/passwd/group and lookup files.
// Podman overlays separate writable tmpfs mounts on /tmp and /run, so their contents do
// not live in this skeleton. The diagnostic host-canary stays outside rootfs.
func writeRunFiles(runDir, home string, mode Mode, hosts hostEntries) error {
	root := filepath.Join(runDir, "rootfs")
	// This is a mount skeleton, not an OS image. Executables and libraries come
	// from read-only host mounts; project, cache, and shared Qwen state persist writes.
	for _, directory := range []string{"usr", "etc", "dev", "proc", "sys", "tmp", "run", "opt/qwen-box-npm", filepath.Join(home, ".qwen")} {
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
