package sysctl

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/pompon0/pompon0-qwen/internal/entrypoint"
	"github.com/pompon0/pompon0-qwen/utils"
	"golang.org/x/sys/unix"
)

type mountTreeRequest struct {
	Path utils.AbsPath
}

func (request mountTreeRequest) Verify() error {
	if !filepath.IsAbs(request.Path.String()) || strings.ContainsRune(request.Path.String(), 0) {
		return fmt.Errorf("mount tree path %q must be an absolute path without NUL bytes", request.Path)
	}
	return nil
}

var mountTreeEntrypoint = entrypoint.Register(launcher)

// launcher clones the inherited mount tree and returns it to the procfs broker.
func launcher(_ context.Context, request mountTreeRequest, _ []*os.File) (entrypoint.Response[struct{}], []*os.File, error) {
	if err := request.Verify(); err != nil {
		return entrypoint.Response[struct{}]{}, nil, fmt.Errorf("Verify(mount tree request): %w", err)
	}
	fd, err := unix.OpenTree(unix.AT_FDCWD, request.Path.String(), unix.OPEN_TREE_CLONE|unix.OPEN_TREE_CLOEXEC|unix.AT_RECURSIVE)
	if err != nil {
		return entrypoint.Response[struct{}]{}, nil, fmt.Errorf("OpenTree(%s): %w", request.Path, err)
	}
	return entrypoint.Response[struct{}]{}, []*os.File{os.NewFile(uintptr(fd), "procfs mount")}, nil
}
