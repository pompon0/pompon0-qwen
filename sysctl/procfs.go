package sysctl

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"

	"github.com/pompon0/pompon0-qwen/utils"
	"golang.org/x/sys/unix"
)

const (
	procSysPath  utils.AbsPath = "/proc/sys"
	procSysFlags               = unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC
)

// The mask for sys stays underneath any sysctl tree the launcher attaches.
// Keep /proc/stat readable for software such as Node.js that parses it.
var procFSHide = []string{
	"acpi", "asound", "cmdline", "config.gz", "cpuinfo", "diskstats", "interrupts",
	"kcore", "keys", "latency_stats", "meminfo", "sched_debug", "schedstat", "scsi",
	"sys", "timer_list", "timer_stats", "uptime", "version",
}

var procFSReadonly = []string{"bus", "fs", "irq", "sysrq-trigger"}

// pidNamespaceFD is an open descriptor that keeps a PID namespace alive.
type pidNamespaceFD int

// Close releases the descriptor's reference to the PID namespace.
func (fd pidNamespaceFD) Close() error {
	return unix.Close(int(fd))
}

// duplicateFile supplies a copy of the namespace descriptor for transfer.
func (fd pidNamespaceFD) duplicateFile() (*os.File, error) {
	duplicate, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("FcntlInt(F_DUPFD_CLOEXEC PID namespace): %w", err)
	}
	return os.NewFile(uintptr(duplicate), "child PID namespace"), nil
}

// verifyChildOf verifies that the namespace is a direct child of the given
// process's PID namespace and is owned by that process's user namespace.
func (fd pidNamespaceFD) verifyChildOf(peerPID int32) error {
	kind, err := unix.IoctlRetInt(int(fd), unix.NS_GET_NSTYPE)
	if err != nil || kind != unix.CLONE_NEWPID {
		return errors.New("procfs broker requires a PID namespace descriptor")
	}
	for _, relation := range []struct {
		name  string
		ioctl uint
	}{{"user", unix.NS_GET_USERNS}, {"pid", unix.NS_GET_PARENT}} {
		related, err := unix.IoctlRetInt(int(fd), relation.ioctl)
		if err != nil {
			return fmt.Errorf("Ioctl(PID namespace %s): %w", relation.name, err)
		}
		path := fmt.Sprintf("/proc/%d/ns/%s", peerPID, relation.name)
		var expected, actual unix.Stat_t
		err = errors.Join(unix.Fstat(related, &actual), unix.Stat(path, &expected))
		_ = unix.Close(related)
		if err != nil {
			return fmt.Errorf("Stat(PID namespace %s): %w", relation.name, err)
		}
		if actual.Dev != expected.Dev || actual.Ino != expected.Ino {
			return fmt.Errorf("procfs broker PID namespace %s does not match peer", relation.name)
		}
	}
	return nil
}

// newPID creates an empty child PID namespace and returns the descriptor
// that keeps it alive. unshare changes only the calling thread's namespace for
// future children. crun joins from another thread, so container init can be
// the first process and receive PID 1.
func newPID() (pidNamespaceFD, error) {
	const threadNS utils.AbsPath = "/proc/thread-self/ns/pid_for_children"
	return inLockedThread(func() (pidNamespaceFD, error) {
		if err := unix.Unshare(unix.CLONE_NEWPID); err != nil {
			return -1, fmt.Errorf("Unshare(child PID namespace): %w", err)
		}
		fd, err := threadNS.OpenFD()
		if errors.Is(err, os.ErrNotExist) {
			return -1, fmt.Errorf("kernel must support opening pid_for_children before PID 1 starts: %w", err)
		}
		if err != nil {
			return -1, fmt.Errorf("Open(child PID namespace): %w", err)
		}
		return pidNamespaceFD(fd), nil
	})
}

// inLockedThread runs task on a separate OS thread and returns its result.
// The runtime retires the worker thread when its goroutine exits while locked.
// task must not spawn goroutines because they may run on other threads without
// the worker's namespace state.
func inLockedThread[R any](task func() (R, error)) (R, error) {
	type result struct {
		value R
		err   error
	}
	done := make(chan result, 1)
	// Reserve the caller's thread while waiting, so the worker must use
	// another thread.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	go func() {
		runtime.LockOSThread()
		value, err := task()
		done <- result{value: value, err: err}
	}()
	res := <-done
	return res.value, res.err
}

// Path gives crun a path to the launcher's namespace descriptor that
// still resolves after crun execs. The launcher must keep the descriptor open.
func (pidNS pidNamespaceFD) Path() utils.AbsPath {
	return utils.AbsPath(fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), pidNS))
}

// newProcFS returns a detached native procfs mount for pidNS. The pidns mount option
// lets the builder stay in its own PID namespace while setting up the tree.
// Network sysctl lookup follows the calling thread's network namespace.
func newProcFS(pidNS pidNamespaceFD) (*os.File, error) {
	fd, err := unix.Fsopen("proc", unix.FSOPEN_CLOEXEC)
	if err != nil {
		return nil, fmt.Errorf("Fsopen(proc): %w", err)
	}
	defer unix.Close(fd)
	if err := unix.FsconfigSetFd(fd, "pidns", int(pidNS)); err != nil {
		return nil, fmt.Errorf("FsconfigSetFd(proc pidns): %w", err)
	}
	if err := unix.FsconfigCreate(fd); err != nil {
		return nil, fmt.Errorf("FsconfigCreate(proc): %w", err)
	}
	tree, err := unix.Fsmount(fd, unix.FSMOUNT_CLOEXEC, unix.MOUNT_ATTR_NOSUID|unix.MOUNT_ATTR_NODEV|unix.MOUNT_ATTR_NOEXEC)
	if err != nil {
		return nil, fmt.Errorf("Fsmount(proc): %w", err)
	}
	return os.NewFile(uintptr(tree), "procfs tree"), nil
}

// newLockedProcFS stages a native procfs, applies the masks and read-only
// binds, and covers the original sysctl tree with an empty mount. It returns a
// detached clone with the masks locked, then tears down the staging mounts.
//
// The staging path lets the worker inherit the attached tree when Linux copies
// the broker's mount namespace into a less-privileged user namespace. That
// copy locks the masks in place. Passing a detached mount FD would leave the
// tree outside the namespace copy and the masks unlocked.
func newLockedProcFS(ctx context.Context, pidNS pidNamespaceFD) (_ *os.File, err error) {
	// Track cleanup errors separately so ownership of a returned mount is
	// clear even when tearing down the staging mounts fails.
	var cleanupErr error
	mount, err := func() (*os.File, error) {
		proc, err := newProcFS(pidNS)
		if err != nil {
			return nil, err
		}
		defer proc.Close()
		temp, err := os.MkdirTemp("/tmp", "code-box-proc-tree-")
		if err != nil {
			return nil, fmt.Errorf("MkdirTemp(procfs tree): %w", err)
		}
		defer func() {
			if err := os.Remove(temp); err != nil {
				cleanupErr = errors.Join(cleanupErr, fmt.Errorf("Remove(procfs tree): %w", err))
			}
		}()
		tree := utils.AbsPath(temp)
		if err := tree.MoveMount(proc); err != nil {
			return nil, err
		}
		defer func() { cleanupErr = tree.Unmount() }()
		if err := maskProc(tree); err != nil {
			return nil, err
		}
		return lockProcFS(ctx, tree)
	}()
	if err != nil {
		return nil, errors.Join(err, cleanupErr)
	}
	if cleanupErr != nil {
		return nil, errors.Join(cleanupErr, mount.Close())
	}
	return mount, nil
}

func newEmptyFS() (*os.File, error) {
	fs, err := unix.Fsopen("tmpfs", unix.FSOPEN_CLOEXEC)
	if err != nil {
		return nil, fmt.Errorf("Fsopen(tmpfs): %w", err)
	}
	defer unix.Close(fs)
	if err := unix.FsconfigSetString(fs, "mode", "0555"); err != nil {
		return nil, fmt.Errorf("FsconfigSetString(tmpfs mode): %w", err)
	}
	if err := unix.FsconfigSetString(fs, "size", "64k"); err != nil {
		return nil, fmt.Errorf("FsconfigSetString(tmpfs size): %w", err)
	}
	if err := unix.FsconfigSetFlag(fs, "ro"); err != nil {
		return nil, fmt.Errorf("FsconfigSetFlag(tmpfs ro): %w", err)
	}
	if err := unix.FsconfigCreate(fs); err != nil {
		return nil, fmt.Errorf("FsconfigCreate(tmpfs): %w", err)
	}
	fd, err := unix.Fsmount(fs, unix.FSMOUNT_CLOEXEC,
		unix.MOUNT_ATTR_RDONLY|unix.MOUNT_ATTR_NOSUID|unix.MOUNT_ATTR_NODEV|unix.MOUNT_ATTR_NOEXEC)
	if err != nil {
		return nil, fmt.Errorf("Fsmount(tmpfs): %w", err)
	}
	return os.NewFile(uintptr(fd), "empty procfs mask"), nil
}

func openMountSource(source utils.AbsPath) (*os.File, error) {
	// O_PATH also works for write-only entries such as /proc/sysrq-trigger.
	fd, err := unix.Open(source.String(), unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("Open(%s): %w", source, err)
	}
	return os.NewFile(uintptr(fd), source.String()), nil
}

func cloneMountPath(target, source utils.AbsPath, readonly bool) error {
	file, err := openMountSource(source)
	if err != nil {
		return err
	}
	defer file.Close()
	return target.CloneMount(file, readonly)
}

// maskProc covers the masked directories, including sys, with clones of one
// detached read-only tmpfs. The clones keep its root alive after the FD closes.
func maskProc(tree utils.AbsPath) error {
	empty, err := newEmptyFS()
	if err != nil {
		return err
	}
	defer empty.Close()
	devNull, err := openMountSource(os.DevNull)
	if err != nil {
		return err
	}
	defer devNull.Close()
	for _, name := range procFSHide {
		entry := tree.Join(name)
		info, err := entry.Lstat()
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("Lstat(%s): %w", entry, err)
		}
		if info.IsDir() {
			err = entry.CloneMount(empty, false)
		} else {
			err = entry.CloneMount(devNull, false)
		}
		if err != nil {
			return err
		}
	}
	for _, name := range procFSReadonly {
		entry := tree.Join(name)
		if err := cloneMountPath(entry, entry, true); err != nil && !errors.Is(err, unix.ENOENT) {
			return err
		}
	}
	return nil
}

// mountProcSys fills the broker's placeholder. Deeper launchers reuse the
// sysctl tree visible in their own container. Only the outer launcher builds
// the initial view from the host's procfs.
func mountProcSys(target, staging utils.AbsPath, inherited bool) (err error) {
	source := procSysPath
	if !inherited {
		if err := prepareProcSys(staging); err != nil {
			return err
		}
		defer func() { err = errors.Join(err, staging.Unmount()) }()
		source = staging
	}
	if err := unix.Mount(source.String(), target.String(), "", unix.MS_BIND|unix.MS_REC, ""); err != nil {
		return fmt.Errorf("Mount(%s on %s): %w", source, target, err)
	}
	return nil
}

// prepareProcSys builds the initial sysctl view in a temporary filesystem.
// It exposes the native network sysctls and read-only cap_last_cap, which
// crun reads during startup. The caller owns the mounted view on success.
func prepareProcSys(sys utils.AbsPath) (err error) {
	if err := sys.Mkdir(0o700); err != nil {
		return fmt.Errorf("Mkdir(proc sysctl source): %w", err)
	}
	if err := unix.Mount("tmpfs", sys.String(), "tmpfs", procSysFlags, "mode=0755,size=64k"); err != nil {
		return fmt.Errorf("Mount(proc sysctl overlay): %w", err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, sys.Unmount())
		}
	}()
	for _, name := range []string{"net", "kernel"} {
		if err := sys.Join(name).Mkdir(0o755); err != nil {
			return fmt.Errorf("Mkdir(proc sysctl %s): %w", name, err)
		}
	}
	capTarget := sys.Join("kernel/cap_last_cap")
	if err := os.WriteFile(capTarget.String(), nil, 0o444); err != nil {
		return fmt.Errorf("WriteFile(cap_last_cap mount point): %w", err)
	}
	if err := cloneMountPath(capTarget, procSysPath.Join("kernel/cap_last_cap"), true); err != nil {
		return err
	}
	if err := cloneMountPath(sys.Join("net"), procSysPath.Join("net"), false); err != nil {
		return err
	}
	if err := unix.Mount("", sys.String(), "", unix.MS_REMOUNT|unix.MS_RDONLY|procSysFlags, ""); err != nil {
		return fmt.Errorf("Mount(read-only proc sysctl overlay): %w", err)
	}
	return nil
}
