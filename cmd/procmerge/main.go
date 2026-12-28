//go:build linux

// procmerge projects a PID-only procfs and a network sysctl tree at one path.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"github.com/pompon0/pompon0-qwen/utils"
	"golang.org/x/sys/unix"
)

func main() {
	flag.Usage = func() {
		fmt.Fprintln(flag.CommandLine.Output(), "Usage: procmerge --pid-proc DIR --net-sysctls DIR MOUNTPOINT")
		flag.PrintDefaults()
	}
	pidProc := flag.String("pid-proc", "", "existing procfs mounted with subset=pid")
	netSysctls := flag.String("net-sysctls", "", "existing bind mount of /proc/sys/net")
	flag.Parse()
	if flag.NArg() != 1 || *pidProc == "" || *netSysctls == "" {
		flag.Usage()
		os.Exit(2)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, *pidProc, *netSysctls, flag.Arg(0))
	cancel()
	if err != nil {
		slog.Error(err.Error())
		os.Exit(1)
	}
}

func run(ctx context.Context, pidProc, netSysctls, mountpoint string) error {
	pidRoot, err := utils.ResolveAbsPath(pidProc)
	if err != nil {
		return fmt.Errorf("ResolveAbsPath(pid-proc): %w", err)
	}
	netRoot, err := utils.ResolveAbsPath(netSysctls)
	if err != nil {
		return fmt.Errorf("ResolveAbsPath(net-sysctls): %w", err)
	}
	destination, err := utils.ResolveAbsPath(mountpoint)
	if err != nil {
		return fmt.Errorf("ResolveAbsPath(mountpoint): %w", err)
	}
	if err := verifyMounts(pidRoot, netRoot, destination); err != nil {
		return err
	}

	view := &procView{pidRoot: pidRoot, unmounted: make(chan struct{})}
	server, err := fs.Mount(destination.String(), view, &fs.Options{
		MountOptions: fuse.MountOptions{
			Name:        "procmerge",
			DirectMount: true,
			Options:     []string{"ro", "nosuid", "nodev", "noexec"},
		},
	})
	if err != nil {
		return fmt.Errorf("Mount(%s): %w", destination, err)
	}
	netTarget := destination.Join("sys/net")
	if err := unix.Mount(netRoot.String(), netTarget.String(), "", unix.MS_BIND, ""); err != nil {
		return errors.Join(fmt.Errorf("Mount(%s): %w", netTarget, err), server.Unmount())
	}
	slog.Info("mounted proc view", "path", destination.String())
	if _, _, err := utils.RecvOrClosed(ctx, view.unmounted); err == nil {
		return nil
	}
	if err := unix.Unmount(netTarget.String(), unix.MNT_DETACH); err != nil {
		return fmt.Errorf("Unmount(%s): %w", netTarget, err)
	}
	if err := server.Unmount(); err != nil {
		return fmt.Errorf("Unmount(%s): %w", destination, err)
	}
	return nil
}

func verifyMounts(pidRoot, netRoot, destination utils.AbsPath) error {
	for _, source := range []utils.AbsPath{pidRoot, netRoot} {
		if destination.Overlap(source) {
			return fmt.Errorf("mountpoint %s overlaps backing path %s", destination, source)
		}
		var stat unix.Statfs_t
		if err := unix.Statfs(source.String(), &stat); err != nil {
			return fmt.Errorf("Statfs(%s): %w", source, err)
		}
		if stat.Type != unix.PROC_SUPER_MAGIC {
			return fmt.Errorf("backing path %s must be on procfs", source)
		}
	}
	if _, err := pidRoot.Join("sys").Lstat(); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%s must be a PID-only procfs mount", pidRoot)
	}
	pid, err := os.Readlink(pidRoot.Join("self").String())
	if err != nil {
		return fmt.Errorf("Readlink(pid-proc self): %w", err)
	}
	if pid != fmt.Sprint(os.Getpid()) {
		return fmt.Errorf("PID procfs %s must show the FUSE server's PID namespace", pidRoot)
	}
	if info, err := netRoot.Join("ipv4/ping_group_range").Lstat(); err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("%s must provide the network sysctl tree", netRoot)
	}
	info, err := destination.Lstat()
	if err != nil {
		return fmt.Errorf("Lstat(mountpoint): %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("mountpoint %s must be a directory", destination)
	}
	return nil
}
