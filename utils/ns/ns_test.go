//go:build linux

package ns

import (
	"bytes"
	"errors"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func TestNetNSStartAndWait(t *testing.T) {
	const inUserNS = "QWEN_TEST_NETNS_USER"
	if os.Getenv(inUserNS) == "" {
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), executable, "-test.run=^TestNetNSStartAndWait$")
		cmd.Env = append(os.Environ(), inUserNS+"=1")
		cmd.SysProcAttr = &syscall.SysProcAttr{
			Cloneflags:  syscall.CLONE_NEWUSER,
			UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
			GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
		}
		output, err := cmd.CombinedOutput()
		if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
			t.Skipf("cannot create a test user namespace: %v", err)
		}
		if err != nil {
			t.Fatalf("run in test user namespace: %v\n%s", err, output)
		}
		return
	}

	if user := GetUser(); user.UID != 0 || user.GID != 0 {
		t.Fatalf("GetUser() = %+v, want namespace UID and GID 0", user)
	}
	if gids, err := AllGIDs(); err != nil || gids != (GIDRange{Low: 0, High: 0}) {
		t.Fatalf("AllGIDs() = %+v, %v, want 0–0", gids, err)
	}

	// Start cannot use this thread. Wait runs here after the starting goroutine returns.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	const currentNS = "/proc/thread-self/ns/net"
	original, err := os.Readlink(currentNS)
	if err != nil {
		t.Fatal(err)
	}
	namespace, err := NewNetNS()
	if err != nil {
		t.Fatal(err)
	}
	target, err := os.Readlink(namespace.Path().String())
	if err != nil {
		t.Fatal(err)
	}
	if target == original {
		t.Fatalf("expected a fresh network namespace, got %s", target)
	}
	loopback, err := namespace.Interface(t.Context(), "lo")
	if err != nil {
		t.Fatal(err)
	}
	if loopback.Flags&net.FlagUp == 0 {
		t.Fatal("loopback is down in the new network namespace")
	}
	var proc unix.Statfs_t
	if err := unix.Statfs("/proc/sys/net/ipv4/ping_group_range", &proc); err != nil {
		t.Fatal(err)
	}
	if proc.Flags&unix.ST_RDONLY == 0 {
		if err := namespace.run(func() error {
			fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, unix.IPPROTO_ICMP)
			if err != nil {
				return err
			}
			return unix.Close(fd)
		}); err != nil {
			t.Fatalf("open a ping socket in the new network namespace: %v", err)
		}
	}

	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-ec", "readlink /proc/self/ns/net; exit 37")
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := namespace.Start(cmd); err != nil {
		t.Fatal(err)
	}
	err = cmd.Wait()
	if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != 37 {
		t.Fatalf("Wait() = %v, want exit status 37", err)
	}
	if got := strings.TrimSpace(output.String()); got != target {
		t.Errorf("child namespace = %q, want %q", got, target)
	}
	if after, err := os.Readlink(currentNS); err != nil || after != original {
		t.Errorf("waiting thread namespace = %q, %v, want %q", after, err, original)
	}
}
