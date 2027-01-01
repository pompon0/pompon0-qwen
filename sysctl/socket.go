package sysctl

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"

	"github.com/pompon0/pompon0-qwen/internal/entrypoint"
	"github.com/pompon0/pompon0-qwen/internal/unixconn"
	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/scope"
	"golang.org/x/sys/unix"
)

const (
	procTimeout               = 5 * time.Second
	socketName                = ".code-box-proc.sock"
	socketPath  utils.AbsPath = "/" + socketName
)

// hasBroker checks whether path holds a procfs broker socket.
func hasBroker(path utils.AbsPath) (bool, error) {
	info, err := path.Lstat()
	if err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return false, fmt.Errorf("%s is not a procfs broker socket", path)
		}
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, fmt.Errorf("Lstat(procfs broker socket): %w", err)
}

// withBroker serves requests from descendants for the lifetime of the outer container.
func withBroker(ctx context.Context, path utils.AbsPath, run func(context.Context) error) error {
	return unixconn.WithServer(utils.Some(path), func(server *unixconn.Server[procAPI]) error {
		return scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
			s.SpawnBg(func() error { return utils.IgnoreCancel(server.Run(ctx, procMethod.Handler(handleProc))) })
			return run(ctx)
		})
	})
}

type procAPI struct{}
type procReq struct{}
type procResp struct{}

var procMethod = unixconn.Register[procAPI, procReq, procResp]("mount")

// handleProc authorizes a request for one child PID namespace and returns its
// locked procfs tree.
func handleProc(ctx context.Context, peer unixconn.Peer, _ procReq, files []*os.File) (procResp, []*os.File, error) {
	if len(files) != 1 {
		return procResp{}, nil, fmt.Errorf("procfs broker requires one PID namespace descriptor, got %d", len(files))
	}
	pidNS, err := verifyProcPeer(peer, int(files[0].Fd()))
	if err != nil {
		return procResp{}, nil, err
	}
	mount, err := newLockedProcFS(ctx, pidNS)
	if err != nil {
		return procResp{}, nil, err
	}
	return procResp{}, []*os.File{mount}, nil
}

// requestProc sends a child PID namespace descriptor to the inherited broker.
// The caller owns the returned detached mount descriptor.
func requestProc(ctx context.Context, pidNS pidNamespaceFD) (*os.File, error) {
	return utils.WithTimeout1(ctx, procTimeout, func(ctx context.Context) (*os.File, error) {
		file, err := pidNS.duplicateFile()
		if err != nil {
			return nil, err
		}
		defer file.Close()
		_, files, err := procMethod.Call(ctx, unixconn.PathAddr[procAPI](socketPath), procReq{}, []*os.File{file})
		if err != nil {
			return nil, fmt.Errorf("Call(procfs broker): %w", err)
		}
		return procMount(files)
	})
}

// verifyProcPeer returns target as a pidNamespaceFD after checking that it refers to a
// direct child PID namespace owned by the connecting launcher's user namespace.
// The request names no broker paths. The caller retains ownership of target.
func verifyProcPeer(peer unixconn.Peer, target int) (pidNamespaceFD, error) {
	credentials, pidfd, err := peer.Process()
	if err != nil {
		return -1, fmt.Errorf("Process(procfs broker peer): %w", err)
	}
	defer pidfd.Close()
	if credentials.Pid <= 0 || credentials.Uid != uint32(os.Geteuid()) || credentials.Gid != uint32(os.Getegid()) {
		return -1, errors.New("procfs broker peer has unexpected credentials")
	}
	pidNS := pidNamespaceFD(target)
	if err := pidNS.verifyChildOf(credentials.Pid); err != nil {
		return -1, err
	}
	// A live peer pins its numeric PID across the proc lookups above.
	exited, err := pidfd.Exited()
	if err != nil {
		return -1, fmt.Errorf("Exited(procfs broker peer): %w", err)
	}
	if exited {
		return -1, errors.New("procfs broker peer exited")
	}
	return pidNS, nil
}

// procMount consumes the single descriptor returned by the worker or broker.
func procMount(files []*os.File) (*os.File, error) {
	if len(files) != 1 {
		for _, file := range files {
			file.Close()
		}
		return nil, fmt.Errorf("procfs response requires one mount descriptor, got %d", len(files))
	}
	return files[0], nil
}

// lockProcFS starts the mount worker in a new user and mount namespace so the
// kernel locks the inherited masks. The worker returns a detached clone over a
// private Unix socket, and the caller owns the returned descriptor.
func lockProcFS(ctx context.Context, path utils.AbsPath) (*os.File, error) {
	var output bytes.Buffer
	_, files, err := mountTreeEntrypoint.Launch(ctx, mountTreeRequest{Path: path}, nil, func(ctx context.Context, call entrypoint.Call) error {
		cmd := call.Command(ctx)
		// Inheriting the tree across a user namespace boundary locks the
		// masks together. Cloning the tree directly in the broker would leave
		// them detachable when the launcher attaches the returned mount.
		cmd.SysProcAttr = &syscall.SysProcAttr{
			Cloneflags:  unix.CLONE_NEWUSER | unix.CLONE_NEWNS,
			UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Geteuid(), Size: 1}},
			GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getegid(), Size: 1}},
		}
		cmd.Stdout, cmd.Stderr = &output, &output
		return cmd.Run()
	})
	if err != nil {
		return nil, fmt.Errorf("run procfs mount worker: %w\n%s", err, output.Bytes())
	}
	return procMount(files)
}
