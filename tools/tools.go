// Package tools discovers and configures the external executables used by qwen-box.
package tools

import (
	"fmt"
	"os"

	"github.com/pompon0/pompon0-qwen/utils"
)

// Tools holds verified executable paths. The read-only /usr mount preserves
// these paths inside the sandbox for Qwen and the isolation probe.
type Tools struct {
	Podman, Pasta, Node, NPM utils.AbsPath
}

// Discover verifies the executables at the system paths shared with the sandbox.
func Discover() (Tools, error) {
	// Our Arch dependencies install these executables at package-owned /usr/bin
	// paths, preserved inside the sandbox by the read-only /usr mount.
	t := Tools{
		Podman: "/usr/bin/podman",
		Pasta:  "/usr/bin/pasta",
		Node:   "/usr/bin/node",
		NPM:    "/usr/bin/npm",
	}
	for _, path := range []utils.AbsPath{t.Podman, t.Pasta, t.Node, t.NPM} {
		info, err := os.Stat(path.String())
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
			return Tools{}, fmt.Errorf("missing executable %s; see help", path)
		}
	}
	return t, nil
}
