package launcher

import (
	"fmt"
	"os"

	"github.com/pompon0/pompon0-qwen/crun"
	"github.com/pompon0/pompon0-qwen/utils"
)

const sandboxLauncherPath utils.AbsPath = "/opt/code-box"

func launcherMount() (crun.Mount, error) {
	executable, err := os.Executable()
	if err != nil {
		return crun.Mount{}, fmt.Errorf("Executable(): %w", err)
	}
	launcher, err := utils.ResolveAbsPath(executable)
	if err != nil {
		return crun.Mount{}, fmt.Errorf("ResolveAbsPath(code-box): %w", err)
	}
	return crun.Mount{Host: utils.Some(launcher)}, nil
}

// writeHostCanary creates the diagnostic file outside the container rootfs.
func writeHostCanary(directory utils.AbsPath) (utils.AbsPath, error) {
	canary := directory.Join("host-canary")
	if err := os.WriteFile(canary.String(), nil, 0o600); err != nil {
		return "", fmt.Errorf("WriteFile(host-canary): %w", err)
	}
	return canary, nil
}
