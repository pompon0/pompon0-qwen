package main

import (
	"context"
	"fmt"
	"net/netip"
	"os"

	"github.com/pompon0/pompon0-qwen/tools"
	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/tcp"
)

// Config holds host paths and tools used to build sandbox mounts and environment.
type Config struct {
	Localnet         []netip.AddrPort          // Explicit TCP/UDP exceptions to fixed non-public blocks, resolved at startup.
	Hosts            map[tcp.Host][]netip.Addr // Resolved endpoints for the sandbox hosts file.
	Project          utils.AbsPath             // Repository mounted at the same absolute path; root .git is read-only.
	WorkingDirectory utils.AbsPath             // Host working directory, a subdirectory of Project.
	// Home is the resolved host home path and the sandbox's HOME.
	Home  utils.AbsPath
	Tools tools.Tools // Host executables used to create and supervise the sandbox.
}

func (c Config) sandboxHome() utils.AbsPath { return c.Home.Join(".cache/qwen-box") }

// discoverConfig resolves explicit localnet entries and builds sandbox configuration from the host working
// directory and environment. It rejects root users and resolves symlinks in the
// working and home directories before choosing the nearest ancestor with a .git
// directory or regular file. The search excludes the filesystem root; a symlink
// or other invalid .git marker causes an error. The sandbox working directory
// uses the same resolved absolute path as the host working directory.
//
// It requires crun, pasta, node, and npm in /usr/bin and the
// distribution seccomp profile.
//
// The sandbox environment uses fixed defaults, inherits TERM (default
// xterm-256color), and forwards only OPENAI_BASE_URL,
// OPENAI_API_KEY, and OPENAI_MODEL from the remaining host environment, including
// explicitly empty values.
func discoverConfig(ctx context.Context, localnet Localnet) (*Config, error) {
	var c Config
	if os.Geteuid() == 0 {
		return nil, fmt.Errorf("run as your ordinary host user, without sudo")
	}
	cwd, err := utils.Getwd()
	if err != nil {
		return nil, err
	}
	home, err := utils.UserHomeDir()
	if err != nil {
		return nil, err
	}
	c.Project, err = findProjectRoot(cwd)
	if err != nil {
		return nil, err
	}
	c.WorkingDirectory = cwd
	c.Tools, err = tools.Discover()
	if err != nil {
		return nil, err
	}
	c.Localnet, c.Hosts, err = localnet.Resolve(ctx)
	if err != nil {
		return nil, err
	}
	c.Home = home
	return &c, nil
}

// findProjectRoot finds the nearest ancestor with a valid Git marker below the filesystem root.
func findProjectRoot(cwd utils.AbsPath) (utils.AbsPath, error) {
	p := cwd
	for {
		pGit := p.Join(".git")
		info, err := pGit.Lstat()
		if err != nil {
			if os.IsNotExist(err) {
				pDir, ok := p.Dir()
				if !ok {
					return "", fmt.Errorf(".git not found among ancestors of %q", cwd)
				}
				p = pDir
				continue
			}
			return "", fmt.Errorf("Lstat(%q): %w", pGit, err)
		}
		// Git uses a directory for ordinary repositories and a regular file
		// for linked worktrees and submodules. Never follow a marker symlink.
		if !info.IsDir() && !info.Mode().IsRegular() {
			return "", fmt.Errorf("invalid marker %q", pGit)
		}
		return p, nil
	}
}

// Environment derives the sandbox environment from Home and allowlisted host variables.
func (c Config) Environment() map[string]string {
	term, ok := os.LookupEnv("TERM")
	if !ok {
		term = "xterm-256color"
	}
	env := map[string]string{
		"HOME":    c.Home.String(),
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
