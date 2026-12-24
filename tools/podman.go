package tools

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/pompon0/pompon0-qwen/utils"
	"golang.org/x/sys/unix"
)

const (
	controlTimeout  = 30 * time.Second
	shutdownTimeout = 3 * time.Second
)

// Podman keeps every command for a sandbox in the same private store.
type Podman struct {
	Executable utils.AbsPath
	User       PodmanUser
}

// PodmanUser is the caller's UID and GID as seen by the workload.
type PodmanUser struct {
	UID, GID int
}

// Stdio provides caller-owned file handles for the container workload.
type Stdio struct {
	Stdin, Stdout, Stderr *os.File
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

// command supplies the runtime, storage paths, and environment shared by both Podman calls.
func (p Podman) command(ctx context.Context, directory utils.AbsPath, args ...string) *exec.Cmd {
	options := []string{
		"--remote=false", "--runtime=crun", "--cgroup-manager=cgroupfs", "--storage-driver=vfs",
		"--root", directory.Join("storage").String(),
		"--runroot", directory.Join("runroot").String(),
		"--tmpdir", directory.Join("libpod/tmp").String(),
	}
	cmd := exec.CommandContext(ctx, p.Executable.String(), append(options, args...)...)
	// Override the caller's runtime directory and avoid leaving a Podman
	// pause process behind after removing this run's store. Use only the
	// storage paths above, including when host storage.conf lists extra stores.
	cmd.Env = append(cmd.Environ(), "XDG_RUNTIME_DIR="+directory.String(), "TMPDIR="+directory.String(), "PODMAN_NO_PAUSE_PROCESS=1",
		"CONTAINERS_STORAGE_CONF=/dev/null",
		// The launcher already mapped the caller to UID/GID 0 for Podman and crun.
		"_CONTAINERS_USERNS_CONFIGURED=done",
		fmt.Sprintf("_CONTAINERS_ROOTLESS_UID=%d", p.User.UID),
		fmt.Sprintf("_CONTAINERS_ROOTLESS_GID=%d", p.User.GID))
	return cmd
}

// Run starts the workload in the caller's prepared network namespace and waits for cleanup.
// Podman and crun require effective UID 0 in the launcher-created setup user namespace.
// An unset stdio runs unattended with stdin, stdout, and stderr connected to the null device.
func (p Podman) Run(ctx context.Context, config ContainerConfig, cmd []string, stdio utils.Option[Stdio]) (err error) {
	if uid := os.Geteuid(); uid != 0 {
		return fmt.Errorf("Podman.Run requires effective UID 0 in the setup user namespace, got %d", uid)
	}
	path, err := os.MkdirTemp("/tmp", "qwen-box-podman-")
	if err != nil {
		return fmt.Errorf("MkdirTemp(Podman runtime): %w", err)
	}
	directory, err := utils.NewAbsPath(path)
	if err != nil {
		return errors.Join(fmt.Errorf("NewAbsPath(Podman runtime): %w", err), os.RemoveAll(path))
	}
	defer func() {
		// If removal fails, keep the store so the container can still be found.
		if cleanupErr := p.remove(ctx, directory, config.Name); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("remove container %s (store %s): %w", config.Name, directory, cleanupErr))
			return
		}
		if cleanupErr := os.RemoveAll(path); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("RemoveAll(Podman runtime): %w", cleanupErr))
		}
	}()

	streams, attached := stdio.Get()
	var terminal []string
	if attached {
		terminal = append(terminal, "--interactive")
		// Request a TTY only when the supplied stdin and stdout are both terminals.
		_, stdinErr := unix.IoctlGetTermios(int(streams.Stdin.Fd()), unix.TCGETS)
		_, stdoutErr := unix.IoctlGetTermios(int(streams.Stdout.Fd()), unix.TCGETS)
		if stdinErr == nil && stdoutErr == nil {
			terminal = append(terminal, "--tty")
		}
	}
	process := p.command(ctx, directory, config.runArguments(p.User, cmd, terminal)...)
	if attached {
		process.Stdin, process.Stdout, process.Stderr = streams.Stdin, streams.Stdout, streams.Stderr
	}
	// Allow graceful shutdown before forcing termination. Reap the Podman CLI
	// before removing the container, including after a partial startup failure.
	process.Cancel = func() error { return process.Process.Signal(syscall.SIGTERM) }
	process.WaitDelay = shutdownTimeout
	err = process.Run()
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// remove uses a fresh context so cleanup also runs after cancellation.
func (p Podman) remove(ctx context.Context, directory utils.AbsPath, name ContainerName) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), controlTimeout)
	defer cancel()
	cmd := p.command(ctx, directory, "rm", "--force", "--ignore", "--time", "3", string(name))
	output, err := cmd.CombinedOutput()
	if err == nil {
		return nil
	}
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		// Cleanup diagnostics must not be interpreted as the workload's exit status.
		return fmt.Errorf("podman rm: %v (%s)", exit, strings.TrimSpace(string(output)))
	}
	return fmt.Errorf("podman rm: %w", err)
}

// runArguments encodes the sandbox configuration for podman run.
func (config ContainerConfig) runArguments(user PodmanUser, cmd, terminal []string) []string {
	args := []string{
		"run", "--rm", "--name", string(config.Name), "--rootfs", "--read-only", "--cgroups=disabled",
		"--cap-drop=all", "--security-opt=no-new-privileges", "--security-opt=label=disable",
		// Reverse the management mapping for the workload, preserving workspace
		// ownership and the nonzero UID needed for its own child UID mappings.
		fmt.Sprintf("--uidmap=%d:0:1", user.UID), fmt.Sprintf("--gidmap=%d:0:1", user.GID),
		fmt.Sprintf("--user=%d:%d", user.UID, user.GID),
		"--pid=private", "--ipc=private", "--uts=private",
		"--network=host", "--device=/dev/net/tun:/dev/net/tun:rw",
		// Preserve the generated hosts, hostname, and resolver files in the rootfs.
		"--no-hosts", "--no-hostname", "--dns=none", "--http-proxy=false", "--log-driver=none", "--init",
		"--tmpfs=/tmp:rw,nosuid,nodev", "--tmpfs=/run:rw,nosuid,nodev",
		"--workdir", config.WorkingDirectory.String(),
	}
	args = append(args, terminal...)
	// Sorting absolute destinations places parent mounts before nested mounts.
	for _, target := range slices.Sorted(maps.Keys(config.Mounts)) {
		args = append(args, "--mount", config.Mounts[target].argument(target))
	}
	for _, key := range slices.Sorted(maps.Keys(config.Environment)) {
		args = append(args, "--env", key+"="+config.Environment[key])
	}
	return append(append(args, "--", config.RootFS.String()), cmd...)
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
