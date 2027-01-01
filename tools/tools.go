// Package tools discovers and configures the external executables used by code-box.
package tools

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/pompon0/pompon0-qwen/utils"
	"golang.org/x/mod/semver"
	"golang.org/x/sys/unix"
)

// SeccompProfile is the containers-common profile used for the workload.
const SeccompProfile utils.AbsPath = "/usr/share/containers/seccomp.json"

// Tools holds verified executable paths. The read-only /usr mount preserves
// these paths inside the sandbox for the harness and the isolation probe.
type Tools struct {
	Crun, Pasta, Node, NPM utils.AbsPath
}

// Discover verifies the executables and minimum versions shared with the sandbox.
func Discover(ctx context.Context) (Tools, error) {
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
	for _, check := range [...]struct {
		name    string
		path    utils.AbsPath
		prefix  string
		minimum toolVersion
	}{
		{name: "crun", path: t.Crun, prefix: "crun version ", minimum: "v1.32.0"},
		{name: "Node.js", path: t.Node, minimum: "v22.0.0"},
	} {
		output, err := exec.CommandContext(ctx, check.path.String(), "--version").Output()
		if err != nil {
			return Tools{}, fmt.Errorf("Output(%s --version): %w", check.name, err)
		}
		if err := verifyVersion(string(output), check.prefix, check.minimum); err != nil {
			return Tools{}, fmt.Errorf("verifyVersion(%s): %w", check.name, err)
		}
	}
	if err := unix.Access(SeccompProfile.String(), unix.R_OK); err != nil {
		return Tools{}, fmt.Errorf("Access(%s): %w", SeccompProfile, err)
	}
	return t, nil
}

type toolVersion string

func verifyVersion(output, prefix string, minimum toolVersion) error {
	line, _, _ := strings.Cut(output, "\n")
	reported, ok := strings.CutPrefix(line, prefix)
	if !ok {
		return fmt.Errorf("unrecognized version output %q", line)
	}
	version := reported
	if prefix != "" {
		version = "v" + reported
		// crun can omit the patch component before a prerelease or build suffix.
		if suffix := strings.IndexAny(version, "-+"); suffix >= 0 && strings.Count(version[:suffix], ".") == 1 {
			version = version[:suffix] + ".0" + version[suffix:]
		}
	}
	if !semver.IsValid(version) {
		return fmt.Errorf("unrecognized version output %q", line)
	}
	if semver.Compare(version, string(minimum)) < 0 {
		return fmt.Errorf("version %s or later is required (found %s)", strings.TrimPrefix(string(minimum), "v"), reported)
	}
	return nil
}
