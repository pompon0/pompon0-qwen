package main

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"strconv"

	"golang.org/x/sys/unix"
)

type containerPID int

// parseContainerPID accepts a positive decimal PID that fits in a signed 32-bit integer.
func parseContainerPID(s string) (containerPID, error) {
	pid, err := strconv.ParseUint(s, 10, 31)
	if err != nil || pid == 0 {
		return 0, fmt.Errorf("invalid container PID %q", s)
	}
	return containerPID(pid), nil
}

// installNetworkPolicy runs only in the short-lived setup process. It leaves
// the calling thread locked after setns so Go cannot reuse it for other work.
func installNetworkPolicy(pid containerPID, policy NetworkPolicy) error {
	target, err := os.Open(fmt.Sprintf("/proc/%d/ns/net", pid))
	if err != nil {
		return fmt.Errorf("open container network namespace: %w", err)
	}
	defer target.Close()

	runtime.LockOSThread()
	currentInfo, err := os.Stat("/proc/thread-self/ns/net")
	if err != nil {
		runtime.UnlockOSThread()
		return fmt.Errorf("stat current network namespace: %w", err)
	}
	targetInfo, err := target.Stat()
	if err != nil {
		runtime.UnlockOSThread()
		return fmt.Errorf("stat container network namespace: %w", err)
	}
	if os.SameFile(currentInfo, targetInfo) {
		runtime.UnlockOSThread()
		return errors.New("container shares the current network namespace")
	}
	if err := unix.Setns(int(target.Fd()), unix.CLONE_NEWNET); err != nil {
		runtime.UnlockOSThread()
		return fmt.Errorf("join container network namespace: %w", err)
	}
	return policy.Install()
}
