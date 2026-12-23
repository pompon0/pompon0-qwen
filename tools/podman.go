package tools

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/pompon0/pompon0-qwen/utils"
)

const controlTimeout = 30 * time.Second

// Podman keeps every command for a sandbox in the same private store.
type Podman struct {
	Executable       utils.AbsPath
	RuntimeDirectory utils.AbsPath
}

// ContainerName identifies a container within the launcher’s Podman store.
type ContainerName string

// Mount binds a host source path into the container. It is read-only by default.
type Mount struct {
	Source   utils.AbsPath
	Writable bool
}

// ContainerConfig describes the filesystem and environment of a qwen-box container.
type ContainerConfig struct {
	Name             ContainerName
	RootFS           utils.AbsPath
	WorkingDirectory utils.AbsPath
	Environment      map[string]string
	Mounts           map[utils.AbsPath]Mount // Keyed by container destination.
}

// Use distinct guest IPs so a localnet host address remains reachable.
// Override Podman's automatic DNS and host aliases with the guest's own addresses,
// which route locally, and suppress advertised resolvers and search domains.
const pastaNetwork = "--network=pasta:-a,10.0.2.100,-n,24,-g,10.0.2.2,-a,fd00:2::100,-g,fd00:2::2," +
	"--no-map-gw,--dns-forward,10.0.2.100,--map-guest-addr,fd00:2::100,--dns,none,--search,none," +
	"-t,none,-u,none,-T,none,-U,none"

// Prepare creates the private runtime directory.
func (p Podman) Prepare() error {
	if err := os.Mkdir(p.RuntimeDirectory.String(), 0o700); err != nil {
		return fmt.Errorf("Mkdir(private Podman directory): %w", err)
	}
	return nil
}

// Command supplies the runtime, storage paths, and environment shared by every Podman call for this run.
func (p Podman) Command(ctx context.Context, args ...string) *exec.Cmd {
	options := []string{
		"--remote=false", "--runtime=crun", "--cgroup-manager=cgroupfs", "--storage-driver=vfs",
		"--root", p.RuntimeDirectory.Join("storage").String(),
		"--runroot", p.RuntimeDirectory.Join("runroot").String(),
		"--tmpdir", p.RuntimeDirectory.Join("libpod/tmp").String(),
	}
	cmd := exec.CommandContext(ctx, p.Executable.String(), append(options, args...)...)
	// Override the caller's runtime directory and avoid leaving a Podman
	// pause process behind after removing this run's store. Use only the
	// storage paths above, including when host storage.conf lists extra stores.
	cmd.Env = append(cmd.Environ(), "XDG_RUNTIME_DIR="+p.RuntimeDirectory.String(), "TMPDIR="+p.RuntimeDirectory.String(), "PODMAN_NO_PAUSE_PROCESS=1",
		"CONTAINERS_STORAGE_CONF=/dev/null")
	return cmd
}

// StartSandbox starts the idle container so the supervisor can install its firewall.
func (p Podman) StartSandbox(ctx context.Context, config ContainerConfig) error {
	_, err := p.Run(ctx, strings.NewReader(""), config.runArguments()...)
	return err
}

// runArguments encodes the sandbox configuration for podman run.
func (config ContainerConfig) runArguments() []string {
	args := []string{
		"run", "--detach", "--rm", "--name", string(config.Name), "--rootfs", "--read-only", "--cgroups=disabled",
		"--cap-drop=all", "--security-opt=no-new-privileges", "--security-opt=label=disable",
		// Keep the caller's nonzero identity so Linux permits a single-ID map
		// in a child user namespace without granting the workload capabilities.
		"--userns=keep-id", "--pid=private", "--ipc=private", "--uts=private",
		fmt.Sprintf("--sysctl=net.ipv4.ping_group_range=%d %d", os.Getgid(), os.Getgid()),
		pastaNetwork, "--device=/dev/net/tun:/dev/net/tun:rw",
		// Preserve the generated hosts, hostname, and resolver files in the rootfs.
		"--no-hosts", "--no-hostname", "--dns=none", "--http-proxy=false", "--log-driver=none", "--init",
		"--tmpfs=/tmp:rw,nosuid,nodev", "--tmpfs=/run:rw,nosuid,nodev",
		"--workdir", config.WorkingDirectory.String(),
	}
	// Sorting absolute destinations places parent mounts before nested mounts.
	for _, target := range slices.Sorted(maps.Keys(config.Mounts)) {
		args = append(args, "--mount", config.Mounts[target].argument(target))
	}
	for _, key := range slices.Sorted(maps.Keys(config.Environment)) {
		args = append(args, "--env", key+"="+config.Environment[key])
	}
	// sleep infinity is the container's main command under --init. It keeps
	// the container alive independently of Qwen, which starts after firewall
	// setup via podman exec. The supervisor removes the container after Qwen exits.
	return append(args, "--", config.RootFS.String(), "/usr/bin/sleep", "infinity")
}

// Run executes a time-limited Podman control command and returns trimmed stdout.
func (p Podman) Run(ctx context.Context, input io.Reader, args ...string) (string, error) {
	if len(args) == 0 {
		return "", errors.New("missing Podman subcommand")
	}
	ctx, cancel := context.WithTimeout(ctx, controlTimeout)
	defer cancel()
	cmd := p.Command(ctx, args...)
	cmd.Stdin = input
	var output, diagnostics bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &diagnostics
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("podman %s: %w (%s)", args[0], err, strings.TrimSpace(diagnostics.String()))
	}
	return strings.TrimSpace(output.String()), nil
}

// argument encodes a single Podman bind mount as CSV so paths may contain commas.
func (m Mount) argument(target utils.AbsPath) string {
	var output strings.Builder
	writer := csv.NewWriter(&output)
	fields := []string{"type=bind", "src=" + m.Source.String(), "dst=" + target.String()}
	if !m.Writable {
		fields = append(fields, "ro=true")
	}
	// strings.Builder writes cannot fail. CSV preserves paths with commas/quotes.
	_ = writer.Write(fields)
	writer.Flush()
	return strings.TrimSuffix(output.String(), "\n")
}
