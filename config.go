package main

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"

	"github.com/pompon0/pompon0-qwen/tools"
)

// Config holds host paths and tools used to build sandbox mounts and environment.
type Config struct {
	Localnet         []netip.AddrPort        // Explicit TCP/UDP exceptions to fixed non-public blocks, resolved at startup.
	Hosts            map[string][]netip.Addr // Resolved endpoints for the sandbox hosts file.
	Project          string                  // Repository mounted at the same absolute path; root .git is read-only.
	WorkingDirectory string                  // Host working directory, a subdirectory of Project.
	// Home is the resolved host home path and the sandbox's HOME.
	Home  string
	Tools tools.Tools // Host executables used to create and supervise the sandbox.
}

func (c Config) sandboxHome() string { return filepath.Join(c.Home, ".cache/qwen-box") }

// discoverConfig resolves explicit localnet entries and builds sandbox configuration from the host working
// directory and environment. It rejects root users and resolves symlinks in the
// working and home directories before choosing the nearest ancestor with a .git
// directory or regular file. The search excludes the filesystem root; a symlink
// or other invalid .git marker causes an error. The sandbox working directory
// uses the same resolved absolute path as the host working directory.
//
// It requires executable podman, node, and npm files in /usr/bin, then
// creates the shared sandbox home at ~/.cache/qwen-box. The resolved sandbox
// home must be outside the repository. Per-launch skeletons are created by runSandbox.
//
// The sandbox environment uses fixed defaults, inherits TERM (default
// xterm-256color), and forwards only OPENAI_BASE_URL,
// OPENAI_API_KEY, and OPENAI_MODEL from the remaining host environment, including
// explicitly empty values. Callers must discard the configuration on error.
func discoverConfig(ctx context.Context, localnet Localnet) (Config, error) {
	var c Config
	if os.Geteuid() == 0 {
		return c, fmt.Errorf("run as your ordinary host user, without sudo")
	}
	cwd, err := os.Getwd()
	if err != nil {
		return c, err
	}
	cwd, err = filepath.EvalSymlinks(cwd)
	if err != nil {
		return c, err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return c, err
	}
	home, err = filepath.EvalSymlinks(home)
	if err != nil {
		return c, err
	}
	c.Project, err = findProjectRoot(cwd)
	if err != nil {
		return c, err
	}
	c.WorkingDirectory = cwd
	c.Tools, err = tools.Discover()
	if err != nil {
		return c, err
	}
	c.Localnet, c.Hosts, err = localnet.Resolve(ctx)
	if err != nil {
		return c, err
	}
	c.Home = home
	if inside(c.sandboxHome(), c.Project) {
		return c, fmt.Errorf("sandbox home must be outside the project")
	}
	if err := os.MkdirAll(c.sandboxHome(), 0o700); err != nil {
		return c, fmt.Errorf("MkdirAll(sandbox home): %w", err)
	}
	sandboxHome, err := filepath.EvalSymlinks(c.sandboxHome())
	if err != nil {
		return c, fmt.Errorf("EvalSymlinks(sandbox home): %w", err)
	}
	if inside(sandboxHome, c.Project) {
		return c, fmt.Errorf("sandbox home must be outside the project")
	}
	return c, nil
}

// inside reports whether path is equal to or below parent by path components.
func inside(path, parent string) bool {
	relative, err := filepath.Rel(parent, path)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

// findProjectRoot finds the nearest ancestor with a valid Git marker below the filesystem root.
func findProjectRoot(cwd string) (string, error) {
	for candidate := cwd; candidate != filepath.Dir(candidate); candidate = filepath.Dir(candidate) {
		marker := filepath.Join(candidate, ".git")
		info, err := os.Lstat(marker)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("inspect Git marker: %w", err)
		}
		// Git uses a directory for ordinary repositories and a regular file
		// for linked worktrees and submodules. Never follow a marker symlink.
		if !info.IsDir() && !info.Mode().IsRegular() {
			return "", fmt.Errorf("refusing invalid Git marker %s: it must be a directory or regular file, not a symlink", marker)
		}
		return candidate, nil
	}
	return "", fmt.Errorf("refusing to expose %s: no .git directory or file in this directory or an eligible parent; run inside a Git repository; / cannot be a project root", cwd)
}

// Environment derives the sandbox environment from Home and allowlisted host variables.
func (c Config) Environment() map[string]string {
	term, ok := os.LookupEnv("TERM")
	if !ok {
		term = "xterm-256color"
	}
	env := map[string]string{
		"HOME":    c.Home,
		"USER":    "qwen",
		"LOGNAME": "qwen",
		"PATH":    "/usr/bin",
		"LANG":    "C.UTF-8",
		"TERM":    term,
		"TMPDIR":  "/tmp",
	}
	for _, name := range []string{"OPENAI_BASE_URL", "OPENAI_API_KEY", "OPENAI_MODEL"} {
		if value, ok := os.LookupEnv(name); ok {
			env[name] = value
		}
	}
	return env
}
