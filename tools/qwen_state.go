package tools

import (
	"errors"
	"fmt"
	"os"

	"github.com/pompon0/pompon0-qwen/utils"
)

// These host-owned inputs are mounted read-only over writable launcher-owned
// Qwen state. Other host .qwen contents, including manual sessions, are not shared.
var qwenSharedConfiguration = [...]string{
	"settings.json", ".env", "QWEN.md", "commands", "skills", "rules",
}

// QwenConfigPaths returns existing host configuration files and directories for read-only mounts.
func QwenConfigPaths(home utils.AbsPath) ([]utils.AbsPath, error) {
	directory := home.Join(".qwen")
	info, err := directory.Lstat()
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("Lstat(host .qwen): %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("host .qwen must be a directory")
	}

	var paths []utils.AbsPath
	for _, name := range qwenSharedConfiguration {
		path := directory.Join(name)
		if info, err := path.Lstat(); err == nil {
			if !info.Mode().IsRegular() && !info.IsDir() {
				return nil, fmt.Errorf("Qwen configuration %s must be a regular file or directory", path)
			}
			paths = append(paths, path)
		} else if !os.IsNotExist(err) {
			return nil, fmt.Errorf("Lstat(Qwen configuration): %w", err)
		}
	}
	return paths, nil
}

// PrepareQwenState creates Qwen's writable state directory in the sandbox home.
func PrepareQwenState(sandboxHome utils.AbsPath) error {
	sandbox, err := sandboxHome.OpenRoot()
	if err != nil {
		return fmt.Errorf("OpenRoot(sandbox home): %w", err)
	}
	defer sandbox.Close()
	if err := sandbox.Mkdir(".qwen", 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("Mkdir(sandbox .qwen): %w", err)
	}
	state, err := sandbox.Lstat(".qwen")
	if err != nil {
		return fmt.Errorf("Lstat(sandbox .qwen): %w", err)
	}
	if !state.IsDir() {
		return fmt.Errorf("sandbox .qwen must be a directory")
	}
	return nil
}
