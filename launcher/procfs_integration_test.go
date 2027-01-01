package launcher

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/pompon0/pompon0-qwen/utils"
	"golang.org/x/sys/unix"
)

func TestCrunRecursiveProcfs(t *testing.T) {
	const depthEnv = "QWEN_TEST_PROC_DEPTH"
	const sysDeviceEnv = "QWEN_TEST_PROC_SYS_DEVICE"
	const probeDepth = 3
	depth := 0
	if raw, ok := os.LookupEnv(depthEnv); ok {
		var err error
		depth, err = strconv.Atoi(raw)
		if err != nil {
			t.Fatal(err)
		}
	}
	if depth > 0 && os.Geteuid() != 0 {
		verifyProcfsWorkload(t)
		if expected, ok := os.LookupEnv(sysDeviceEnv); ok && expected != procSysDevice(t) {
			t.Fatalf("nested launcher did not reuse the inherited sysctl filesystem (device %s)", expected)
		}
		fmt.Printf("verified procfs at depth %d\n", depth)
		if depth == probeDepth {
			return
		}
	}
	config, ready := testCrun(t)
	if !ready {
		return
	}
	if depth > 0 {
		// The setup supervisor has mount privileges in its own user namespace.
		// It must inherit the outer procfs as a tree with locked masks.
		if err := unix.Unmount("/proc/sys", unix.MNT_DETACH); !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.EPERM) {
			t.Fatalf("Unmount(/proc/sys) = %v, want locked mount", err)
		}
		verifyProcDirectoryMasks(t)
		alternate := t.TempDir()
		if err := unix.Mount("/proc", alternate, "", unix.MS_BIND, ""); !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.EPERM) {
			if err == nil {
				_ = unix.Unmount(alternate, unix.MNT_DETACH)
			}
			t.Fatalf("Mount(nonrecursive /proc bind) = %v, want locked mount", err)
		}
		config.Environment[sysDeviceEnv] = procSysDevice(t)
	}
	output, err := os.CreateTemp(t.TempDir(), "output")
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	config.Files[1], config.Files[2] = output, output
	config.Environment[depthEnv] = strconv.Itoa(depth + 1)
	config.Cmd = []string{sandboxLauncherPath.String(), "-test.run=^TestCrunRecursiveProcfs$", "-test.v"}
	runErr := config.Run(t.Context())
	log, err := os.ReadFile(output.Name())
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s", log)
	if runErr != nil {
		t.Fatal(runErr)
	}
	if !strings.Contains(string(log), fmt.Sprintf("verified procfs at depth %d", probeDepth)) {
		t.Fatalf("container stopped before verifying depth %d", probeDepth)
	}
}

func verifyProcDirectoryMasks(t *testing.T) {
	t.Helper()
	var firstMask utils.Option[unix.Stat_t]
	for _, path := range []string{"/proc/acpi", "/proc/asound", "/proc/scsi"} {
		entries, err := os.ReadDir(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || len(entries) != 0 {
			t.Fatalf("ReadDir(%s) = %v, %v, want an empty mask", path, entries, err)
		}
		var info unix.Stat_t
		if err := unix.Stat(path, &info); err != nil {
			t.Fatal(err)
		}
		if first, ok := firstMask.Get(); ok && (info.Dev != first.Dev || info.Ino != first.Ino) {
			t.Fatalf("%s does not share the directory masks' tmpfs root", path)
		}
		firstMask = utils.Some(info)
		if err := unix.Mount("tmpfs", path, "tmpfs", unix.MS_RDONLY|unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, "size=64k"); err != nil {
			t.Fatalf("mount over directory mask %s: %v", path, err)
		}
		if err := unix.Unmount(path, unix.MNT_DETACH); err != nil {
			t.Fatalf("detach test mount over %s: %v", path, err)
		}
		if err := unix.Unmount(path, unix.MNT_DETACH); !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.EPERM) {
			t.Fatalf("Unmount(%s) = %v, want the underlying mask to stay locked", path, err)
		}
	}
}

func procSysDevice(t *testing.T) string {
	t.Helper()
	var info unix.Stat_t
	if err := unix.Stat("/proc/sys", &info); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprint(info.Dev)
}

func verifyProcfsWorkload(t *testing.T) {
	t.Helper()
	if os.Getpid() != 1 {
		t.Fatalf("container PID = %d, want 1", os.Getpid())
	}
	if os.Getppid() != 0 {
		t.Fatalf("container parent PID = %d, want 0 for a parent outside the PID namespace", os.Getppid())
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		t.Fatal(err)
	}
	var pids []int
	for _, entry := range entries {
		if pid, err := strconv.Atoi(entry.Name()); err == nil {
			pids = append(pids, pid)
		}
	}
	// At startup this process is the only one in the namespace.
	if !slices.Equal(pids, []int{1}) {
		t.Fatalf("/proc lists PIDs %v, want only 1", pids)
	}
	if err := exec.CommandContext(t.Context(), "/proc/self/exe", "-test.list=^$").Run(); err != nil {
		t.Fatalf("re-exec /proc/self/exe: %v", err)
	}
	file, err := os.CreateTemp("/tmp", "unlinked")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := file.WriteString("procfs probe"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(file.Name()); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/self/fd/%d", file.Fd()))
	if err != nil || string(data) != "procfs probe" {
		t.Fatalf("read deleted file through /proc/self/fd: %q, %v", data, err)
	}
	kernel, err := os.ReadDir("/proc/sys/kernel")
	if err != nil || len(kernel) != 1 || kernel[0].Name() != "cap_last_cap" {
		t.Fatalf("procfs kernel sysctls = %v, %v", kernel, err)
	}
	var devNull unix.Stat_t
	if err := unix.Stat(os.DevNull, &devNull); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"cmdline", "cpuinfo", "kcore", "meminfo", "schedstat", "uptime", "version"} {
		var mask unix.Stat_t
		err := unix.Stat("/proc/"+name, &mask)
		if name != "kcore" && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || mask.Mode&unix.S_IFMT != unix.S_IFCHR || mask.Rdev != devNull.Rdev {
			t.Fatalf("/proc/%s does not resolve to the /dev/null mask: mode %o, device %d, error %v", name, mask.Mode, mask.Rdev, err)
		}
	}
	data, err = os.ReadFile("/proc/stat")
	if err != nil || !strings.HasPrefix(string(data), "cpu ") {
		t.Fatalf("/proc/stat must expose CPU statistics for runtime compatibility: %v", err)
	}
	const pingRange utils.AbsPath = "/proc/sys/net/ipv4/ping_group_range"
	data, err = pingRange.ReadFile()
	want := fmt.Sprintf("%d\t%d", os.Getgid(), os.Getgid())
	if err != nil || strings.TrimSpace(string(data)) != want {
		t.Fatalf("ping_group_range = %q, %v, want %q", data, err, want)
	}
}
