package launcher

import (
	"fmt"

	"github.com/pompon0/pompon0-qwen/crun"
	"github.com/pompon0/pompon0-qwen/host"
	"github.com/pompon0/pompon0-qwen/utils"
)

// workspaceMounts prepares the named sandbox's persistent home and Qwen state
// and mounts the home alongside the project.
func workspaceMounts(config *host.Config, sandboxHome utils.AbsPath, extra map[utils.AbsPath]crun.Mount) (map[utils.AbsPath]crun.Mount, error) {
	home, project := config.Home(), config.Project()
	if sandboxHome.Overlap(project) {
		return nil, fmt.Errorf("sandbox home %s overlaps the project %s", sandboxHome, project)
	}
	resolvedHome, err := sandboxHome.MkdirAll(0o700)
	if err != nil {
		return nil, fmt.Errorf("MkdirAll(sandbox home): %w", err)
	}
	if resolvedHome.Overlap(project) {
		return nil, fmt.Errorf("sandbox home %s overlaps the project %s", resolvedHome, project)
	}
	// Protect repository metadata within the otherwise writable project.
	// A bind mount also supports the .git file used by worktrees/submodules.
	gitPath := config.ProjectGit()
	mounts := map[utils.AbsPath]crun.Mount{
		home:    {Host: utils.Some(resolvedHome), Writable: true},
		project: {Host: utils.Some(project), Writable: true},
		gitPath: {Host: utils.Some(gitPath)},
	}
	for target, mount := range extra {
		if _, exists := mounts[target]; exists {
			return nil, fmt.Errorf("duplicate mount destination %q", target)
		}
		mounts[target] = mount
	}
	if err := prepareQwenState(resolvedHome); err != nil {
		return nil, fmt.Errorf("prepareQwenState(%s): %w", resolvedHome, err)
	}
	return mounts, nil
}
