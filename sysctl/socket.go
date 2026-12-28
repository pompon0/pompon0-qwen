package sysctl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/pompon0/pompon0-qwen/internal/entrypoint"
	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/scope"
	"golang.org/x/sys/unix"
)

const (
	procTimeout               = 5 * time.Second
	socketName                = ".qwen-box-proc.sock"
	socketPath  utils.AbsPath = "/" + socketName
)

// fdPacket carries JSON status on the broker and worker sockets. On success
// the body is an empty JSON object and the descriptor travels via SCM_RIGHTS.
type fdPacket struct {
	Error string `json:",omitempty"`
}

// hasBroker checks whether the launcher inherited a broker socket at the
// fixed container path.
func hasBroker() (bool, error) {
	info, err := socketPath.Lstat()
	if err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return false, fmt.Errorf("%s is not a procfs broker socket", socketPath)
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
	listener, err := net.ListenUnix("unixpacket", &net.UnixAddr{Name: path.String(), Net: "unixpacket"})
	if err != nil {
		return fmt.Errorf("ListenUnix(procfs broker): %w", err)
	}
	return scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error { return serveProc(ctx, listener) })
		defer listener.Close()
		return run(ctx)
	})
}

// serveProc handles one request per connection until the listener closes.
func serveProc(ctx context.Context, listener *net.UnixListener) error {
	for {
		conn, err := listener.AcceptUnix()
		if errors.Is(err, net.ErrClosed) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("AcceptUnix(procfs broker): %w", err)
		}
		if err := handleProc(ctx, conn); err != nil && ctx.Err() == nil {
			slog.Debug("procfs request failed", "error", err)
		}
		conn.Close()
	}
}

// handleProc verifies a request for one child PID namespace and replies with
// its locked procfs tree or the setup error.
func handleProc(ctx context.Context, conn *net.UnixConn) error {
	return utils.WithTimeout(ctx, procTimeout, func(ctx context.Context) error {
		deadline, _ := ctx.Deadline()
		if err := conn.SetDeadline(deadline); err != nil {
			return err
		}
		fd, err := readFD(conn)
		if err != nil {
			return err
		}
		defer unix.Close(fd)
		pidNS, err := verifyProcPeer(conn, fd)
		if err != nil {
			return writeFDPacket(conn, fdPacket{Error: err.Error()}, utils.None[int]())
		}
		mount, err := newLockedProcFS(ctx, pidNS)
		if err != nil {
			return writeFDPacket(conn, fdPacket{Error: err.Error()}, utils.None[int]())
		}
		defer mount.Close()
		return writeFDPacket(conn, fdPacket{}, utils.Some(int(mount.Fd())))
	})
}

// requestProc sends a child PID namespace descriptor to the inherited broker.
// The caller owns the returned detached mount descriptor.
func requestProc(ctx context.Context, pidNS pidFD) (*os.File, error) {
	return utils.WithTimeout1(ctx, procTimeout, func(ctx context.Context) (*os.File, error) {
		deadline, _ := ctx.Deadline()
		conn, err := (&net.Dialer{}).DialContext(ctx, "unixpacket", socketPath.String())
		if err != nil {
			return nil, fmt.Errorf("DialContext(procfs broker): %w", err)
		}
		defer conn.Close()
		packet := conn.(*net.UnixConn)
		if err := packet.SetDeadline(deadline); err != nil {
			return nil, err
		}
		if err := writeFDPacket(packet, fdPacket{}, utils.Some(int(pidNS))); err != nil {
			return nil, err
		}
		tree, err := readMountFile(packet)
		if err != nil {
			return nil, fmt.Errorf("read procfs broker response: %w", err)
		}
		return tree, nil
	})
}

// verifyProcPeer returns target as a pidFD after checking that it refers to a
// direct child PID namespace owned by the connecting launcher's user namespace.
// The request names no broker paths. The caller retains ownership of target.
func verifyProcPeer(conn *net.UnixConn, target int) (pidFD, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return -1, fmt.Errorf("SyscallConn(procfs broker): %w", err)
	}
	var peer *unix.Ucred
	var pidfd int
	var sockErr error
	if err := raw.Control(func(fd uintptr) {
		peer, sockErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
		if sockErr == nil {
			pidfd, sockErr = unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_PEERPIDFD)
		}
	}); err != nil {
		return -1, fmt.Errorf("Control(procfs broker socket): %w", err)
	}
	if sockErr != nil {
		return -1, fmt.Errorf("Getsockopt(procfs broker peer): %w", sockErr)
	}
	defer unix.Close(pidfd)
	if peer.Pid <= 0 || peer.Uid != uint32(os.Geteuid()) || peer.Gid != uint32(os.Getegid()) {
		return -1, errors.New("procfs broker peer has unexpected credentials")
	}
	kind, err := unix.IoctlRetInt(target, unix.NS_GET_NSTYPE)
	if err != nil || kind != unix.CLONE_NEWPID {
		return -1, errors.New("procfs broker requires a PID namespace descriptor")
	}
	for _, relation := range []struct {
		name  string
		ioctl uint
	}{{"user", unix.NS_GET_USERNS}, {"pid", unix.NS_GET_PARENT}} {
		fd, err := unix.IoctlRetInt(target, relation.ioctl)
		if err != nil {
			return -1, fmt.Errorf("Ioctl(PID namespace %s): %w", relation.name, err)
		}
		path := fmt.Sprintf("/proc/%d/ns/%s", peer.Pid, relation.name)
		var expected, actual unix.Stat_t
		err = errors.Join(unix.Fstat(fd, &actual), unix.Stat(path, &expected))
		unix.Close(fd)
		if err != nil {
			return -1, fmt.Errorf("Stat(PID namespace %s): %w", relation.name, err)
		}
		if actual.Dev != expected.Dev || actual.Ino != expected.Ino {
			return -1, fmt.Errorf("procfs broker PID namespace %s does not match peer", relation.name)
		}
	}
	// A live peer pins its numeric PID across the proc lookups above.
	ready, err := unix.Poll([]unix.PollFd{{Fd: int32(pidfd), Events: unix.POLLIN}}, 0)
	if err != nil {
		return -1, fmt.Errorf("Poll(procfs broker peer): %w", err)
	}
	if ready != 0 {
		return -1, errors.New("procfs broker peer exited")
	}
	return pidFD(target), nil
}

// writeFDPacket sends one JSON packet, with a descriptor attached when present.
// Sending the descriptor leaves it open in the sender.
func writeFDPacket(conn *net.UnixConn, value fdPacket, fd utils.Option[int]) error {
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("Marshal(descriptor packet): %w", err)
	}
	var control []byte
	if fd, ok := fd.Get(); ok {
		control = unix.UnixRights(fd)
	}
	if _, _, err := conn.WriteMsgUnix(data, control, nil); err != nil {
		return fmt.Errorf("WriteMsgUnix(descriptor packet): %w", err)
	}
	return nil
}

// readFD receives either one descriptor or a remote error. It closes the
// descriptors it collected if validation fails.
func readFD(conn *net.UnixConn) (_ int, err error) {
	var data [4096]byte
	control := make([]byte, unix.CmsgSpace(4))
	n, oob, flags, _, err := conn.ReadMsgUnix(data[:], control)
	if err != nil {
		return -1, fmt.Errorf("ReadMsgUnix(descriptor packet): %w", err)
	}
	messages, err := unix.ParseSocketControlMessage(control[:oob])
	if err != nil {
		return -1, fmt.Errorf("ParseSocketControlMessage(descriptor packet): %w", err)
	}
	var files []int
	defer func() {
		if err != nil {
			for _, fd := range files {
				unix.Close(fd)
			}
		}
	}()
	for _, message := range messages {
		fds, err := unix.ParseUnixRights(&message)
		if err != nil {
			return -1, fmt.Errorf("ParseUnixRights(descriptor packet): %w", err)
		}
		files = append(files, fds...)
	}
	if flags&(unix.MSG_TRUNC|unix.MSG_CTRUNC) != 0 {
		return -1, errors.New("truncated descriptor packet")
	}
	var packet fdPacket
	if err := json.Unmarshal(data[:n], &packet); err != nil {
		return -1, fmt.Errorf("Unmarshal(descriptor packet): %w", err)
	}
	if packet.Error != "" {
		return -1, errors.New(packet.Error)
	}
	if len(files) != 1 {
		return -1, errors.New("descriptor packet requires exactly one descriptor")
	}
	return files[0], nil
}

// readMountFile wraps a received mount descriptor for AbsPath.MoveMount.
// The caller must close the returned file.
func readMountFile(conn *net.UnixConn) (*os.File, error) {
	fd, err := readFD(conn)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), "procfs mount"), nil
}

// lockProcFS starts the mount worker in a new user and mount namespace so the
// kernel locks the inherited masks. The worker returns a detached clone over a
// private socket pair, and the caller owns the returned descriptor.
func lockProcFS(ctx context.Context, path utils.AbsPath) (*os.File, error) {
	var output bytes.Buffer
	_, files, err := mountTreeEntrypoint.Run(ctx, mountTreeRequest{Path: path}, nil, func(cmd *exec.Cmd) {
		// Inheriting the tree across a user namespace boundary locks the
		// masks together. Cloning the tree directly in the broker would leave
		// them detachable when the launcher attaches the returned mount.
		cmd.SysProcAttr = &syscall.SysProcAttr{
			Cloneflags:  unix.CLONE_NEWUSER | unix.CLONE_NEWNS,
			UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Geteuid(), Size: 1}},
			GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getegid(), Size: 1}},
		}
		cmd.Stdout, cmd.Stderr = &output, &output
	})
	if err != nil {
		return nil, fmt.Errorf("run procfs mount worker: %w\n%s", err, output.Bytes())
	}
	if len(files) != 1 {
		entrypoint.CloseFiles(files)
		return nil, fmt.Errorf("mount worker returned %d descriptors, want one", len(files))
	}
	return files[0], nil
}
