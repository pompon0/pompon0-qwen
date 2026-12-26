// Package host discovers the host paths and tools used by the sandbox.
package host

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/pompon0/pompon0-qwen/tools"
	"github.com/pompon0/pompon0-qwen/utils"
)

// Config holds resolved host paths and executables.
// WD >= Project > Home: the working directory is at or below the project root,
// and the project root is strictly below the host home directory.
type Config struct {
	home    utils.AbsPath
	project utils.AbsPath
	wd      utils.AbsPath
	tools   tools.Tools
}

// Home is the host home path, also used as the container's HOME.
func (c *Config) Home() utils.AbsPath { return c.home }

// Project is the repository mounted at the same absolute path inside the sandbox.
func (c *Config) Project() utils.AbsPath { return c.project }

// ProjectGit is the project's .git directory or worktree gitfile.
func (c *Config) ProjectGit() utils.AbsPath { return c.project.Join(".git") }

// WD is the working directory used at the same absolute path inside the sandbox.
func (c *Config) WD() utils.AbsPath { return c.wd }

// Tools returns the host executables used to create and supervise the sandbox.
func (c *Config) Tools() tools.Tools { return c.tools }

// DiscoverConfig resolves symlinks in the working and home directories
// before choosing the nearest ancestor with a .git directory or regular file.
// The search excludes the filesystem root; a symlink or other invalid .git
// marker causes an error. The sandbox uses the same resolved working directory.
//
// It requires crun, pasta, node, and npm in /usr/bin and the
// distribution seccomp profile.
func DiscoverConfig(ctx context.Context) (*Config, error) {
	wd, err := utils.Getwd()
	if err != nil {
		return nil, err
	}
	home, err := utils.UserHomeDir()
	if err != nil {
		return nil, err
	}
	project, err := discoverProject(wd)
	if err != nil {
		return nil, err
	}
	projectRel, err := home.Rel(project)
	if err != nil {
		return nil, fmt.Errorf("Rel(project %q from host home %q): %w", project, home, err)
	}
	if projectRel == "." || !filepath.IsLocal(projectRel) {
		return nil, fmt.Errorf("project %q must be strictly inside host home %q", project, home)
	}
	wdRel, err := project.Rel(wd)
	if err != nil {
		return nil, fmt.Errorf("Rel(working directory %q from project %q): %w", wd, project, err)
	}
	if !filepath.IsLocal(wdRel) {
		return nil, fmt.Errorf("working directory %q must be inside project %q or equal to it", wd, project)
	}

	hostTools, err := tools.Discover(ctx)
	if err != nil {
		return nil, err
	}
	return &Config{home: home, project: project, wd: wd, tools: hostTools}, nil
}

// discoverProject finds the nearest ancestor with a valid Git marker below the filesystem root.
func discoverProject(cwd utils.AbsPath) (utils.AbsPath, error) {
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
