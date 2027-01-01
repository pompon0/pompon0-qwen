// Package sysctl prepares private procfs and sysctl mounts for rootless containers.
package sysctl

import (
	"context"
	"errors"
	"fmt"
	"os"

	specs "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/pompon0/pompon0-qwen/utils"
)

// Proc supplies the OCI configuration for the prepared procfs and broker socket.
// Its mount sources and PID namespace path are valid only during WithProc's
// callback.
type Proc struct {
	Mounts       [2]specs.Mount
	PIDNamespace specs.LinuxNamespace
}

// WithProc prepares a masked procfs for a new child PID namespace, fills its
// sysctl placeholder, and calls run with the OCI configuration. It keeps the
// mounts and namespace alive until run returns.
//
// The outer launcher builds its own tree directly and serves requests from
// descendants. Nested launchers request their tree through the inherited socket
// and reuse the sysctl view already mounted in their container.
func WithProc(ctx context.Context, run func(context.Context, Proc) error) (err error) {
	inherited, err := hasBroker(socketPath)
	if err != nil {
		return err
	}
	pidNS, err := newPID()
	if err != nil {
		return err
	}
	defer pidNS.Close()

	temp, err := os.MkdirTemp("/tmp", "code-box-proc-")
	if err != nil {
		return fmt.Errorf("MkdirTemp(procfs setup): %w", err)
	}
	directory := utils.AbsPath(temp)
	proc := directory.Join("proc")
	mounted := false
	defer func() {
		if mounted {
			if detachErr := proc.Unmount(); detachErr != nil {
				err = errors.Join(err, detachErr)
				return
			}
		}
		if removeErr := os.RemoveAll(temp); removeErr != nil {
			err = errors.Join(err, fmt.Errorf("RemoveAll(procfs setup): %w", removeErr))
		}
	}()
	if err := proc.Mkdir(0o700); err != nil {
		return fmt.Errorf("Mkdir(procfs mount point): %w", err)
	}
	var mount *os.File
	if inherited {
		mount, err = requestProc(ctx, pidNS)
	} else {
		mount, err = newLockedProcFS(ctx, pidNS)
	}
	if err != nil {
		return err
	}
	attachErr := proc.MoveMount(mount)
	mount.Close()
	if attachErr != nil {
		return attachErr
	}
	mounted = true
	if err := mountProcSys(proc.Join("sys"), directory.Join("sysctls"), inherited); err != nil {
		return err
	}

	socket := socketPath
	if !inherited {
		socket = directory.Join(socketName)
	}
	setup := Proc{
		Mounts: [2]specs.Mount{
			{Destination: "/proc", Type: "bind", Source: proc.String(), Options: []string{"rbind", "nosuid", "noexec", "nodev"}},
			{Destination: socketPath.String(), Type: "bind", Source: socket.String(), Options: []string{"rbind", "rro"}},
		},
		PIDNamespace: specs.LinuxNamespace{Type: specs.PIDNamespace, Path: pidNS.Path().String()},
	}
	if inherited {
		return run(ctx, setup)
	}
	return withBroker(ctx, socket, func(ctx context.Context) error { return run(ctx, setup) })
}
