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

type mountTreeResp struct{}

func (request mountTreeRequest) Verify() error {
	if !filepath.IsAbs(request.Path.String()) || strings.ContainsRune(request.Path.String(), 0) {
		return fmt.Errorf("mount tree path %q must be an absolute path without NUL bytes", request.Path)
	}
	return nil
}

type launcher struct{}

var mountTreeEntrypoint = entrypoint.Register(launcher{})

// Handle clones the inherited mount tree and returns it to the procfs broker.
func (launcher) Handle(_ context.Context, request mountTreeRequest, _ []*os.File) (mountTreeResp, []*os.File, error) {
	if err := request.Verify(); err != nil {
		return mountTreeResp{}, nil, fmt.Errorf("Verify(mount tree request): %w", err)
	}
	fd, err := unix.OpenTree(unix.AT_FDCWD, request.Path.String(), unix.OPEN_TREE_CLONE|unix.OPEN_TREE_CLOEXEC|unix.AT_RECURSIVE)
	if err != nil {
		return mountTreeResp{}, nil, fmt.Errorf("OpenTree(%s): %w", request.Path, err)
	}
	return mountTreeResp{}, []*os.File{os.NewFile(uintptr(fd), "procfs mount")}, nil
}
