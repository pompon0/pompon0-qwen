package launcher

import (
	"errors"
	"fmt"
	"os"

	"github.com/pompon0/pompon0-qwen/utils"
)

// prepareQwenState creates Qwen's writable state directory in the sandbox home.
func prepareQwenState(home utils.AbsPath) error {
	sandbox, err := home.OpenRoot()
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
