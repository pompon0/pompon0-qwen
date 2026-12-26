// Package tools discovers and configures the external executables used by qwen-box.
package tools

import (
	"fmt"
	"os"

	"github.com/pompon0/pompon0-qwen/crun"
	"github.com/pompon0/pompon0-qwen/utils"
	"golang.org/x/sys/unix"
)

// Tools holds verified executable paths. The read-only /usr mount preserves
// these paths inside the sandbox for Qwen and the isolation probe.
type Tools struct {
	Crun, Pasta, Node, NPM utils.AbsPath
}

// Discover verifies the executables at the system paths shared with the sandbox.
func Discover() (Tools, error) {
	// Our Arch dependencies install these executables at package-owned /usr/bin
	// paths, preserved inside the sandbox by the read-only /usr mount.
	t := Tools{
		Crun:  "/usr/bin/crun",
		Pasta: "/usr/bin/pasta",
		Node:  "/usr/bin/node",
		NPM:   "/usr/bin/npm",
	}
	for _, path := range []*utils.AbsPath{&t.Crun, &t.Pasta, &t.Node, &t.NPM} {
		resolved, err := utils.ResolveAbsPath(path.String())
		if err != nil {
			return Tools{}, fmt.Errorf("resolve executable %s: %w", *path, err)
		}
		info, err := os.Stat(resolved.String())
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
			return Tools{}, fmt.Errorf("missing executable %s; see help", resolved)
		}
		*path = resolved
	}
	if err := unix.Access(crun.SeccompProfile.String(), unix.R_OK); err != nil {
		return Tools{}, fmt.Errorf("Access(%s): %w", crun.SeccompProfile, err)
	}
	return t, nil
}
