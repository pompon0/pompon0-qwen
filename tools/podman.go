package tools

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const controlTimeout = 30 * time.Second

// Podman keeps every command for a sandbox in the same private store.
type Podman struct {
	executable string
	directory  string
	imageCache string
}

// NewPodman configures private runtime state and the launcher-only image cache.
func NewPodman(executable, directory, cacheRoot string) Podman {
	return Podman{
		executable: executable,
		directory:  directory,
		imageCache: filepath.Join(cacheRoot, ".local/share/containers/storage"),
	}
}

// Prepare creates the private runtime directory and prepares the shared image cache.
func (p Podman) Prepare() error {
	if err := os.Mkdir(p.directory, 0o700); err != nil {
		return fmt.Errorf("Mkdir(private Podman directory): %w", err)
	}
	if err := os.MkdirAll(p.imageCache, 0o700); err != nil {
		return fmt.Errorf("MkdirAll(Podman image cache): %w", err)
	}
	return nil
}

// Command supplies the runtime, storage paths, and environment shared by every Podman call for this run.
func (p Podman) Command(ctx context.Context, args ...string) *exec.Cmd {
	options := []string{
		"--remote=false", "--runtime=crun", "--cgroup-manager=cgroupfs", "--storage-driver=vfs",
		"--root", filepath.Join(p.directory, "storage"),
		"--runroot", filepath.Join(p.directory, "runroot"),
		"--tmpdir", filepath.Join(p.directory, "libpod/tmp"),
		"--imagestore", p.imageCache,
	}
	cmd := exec.CommandContext(ctx, p.executable, append(options, args...)...)
	// Override the caller's runtime directory and avoid leaving a Podman
	// pause process behind after removing this run's store. Use only the
	// storage paths above, including when host storage.conf lists extra stores.
	cmd.Env = append(cmd.Environ(), "XDG_RUNTIME_DIR="+p.directory, "TMPDIR="+p.directory, "PODMAN_NO_PAUSE_PROCESS=1",
		"CONTAINERS_STORAGE_CONF=/dev/null")
	return cmd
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

// BindMount encodes a single Podman bind mount as CSV so paths may contain commas.
func BindMount(source, target string, writable bool) string {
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
