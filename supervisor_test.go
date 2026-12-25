package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pompon0/pompon0-qwen/sandbox/rootfs"
	"github.com/pompon0/pompon0-qwen/tools"
	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/ns"
	"github.com/pompon0/pompon0-qwen/utils/scope"
	"golang.org/x/sys/unix"
)

// inSandboxSupervisor re-executes a test using the launcher's setup namespaces.
func inSandboxSupervisor(t *testing.T) (ns.User, bool) {
	t.Helper()
	const child = "QWEN_TEST_SANDBOX_SUPERVISOR"
	const callerUID = "QWEN_TEST_CALLER_UID"
	const callerGID = "QWEN_TEST_CALLER_GID"
	if os.Getenv(child) == t.Name() {
		uid, err := strconv.ParseUint(os.Getenv(callerUID), 10, 32)
		if err != nil {
			t.Fatal(err)
		}
		gid, err := strconv.ParseUint(os.Getenv(callerGID), 10, 32)
		if err != nil {
			t.Fatal(err)
		}
		return ns.User{UID: uint32(uid), GID: uint32(gid)}, true
	}
	if os.Geteuid() == 0 {
		t.Skip("requires a non-root caller")
	}
	user := ns.GetUser()
	cmd, err := sandboxProcess(t.Context(), user, []string{"-test.run=^" + regexp.QuoteMeta(t.Name()) + "$", "-test.v"})
	if err != nil {
		t.Fatal(err)
	}
	cmd.Env = append(os.Environ(), child+"="+t.Name(), fmt.Sprintf("%s=%d", callerUID, user.UID), fmt.Sprintf("%s=%d", callerGID, user.GID))
	output, err := cmd.CombinedOutput()
	if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
		t.Skipf("cannot create the setup namespaces: %v", err)
	}
	if err != nil {
		t.Fatalf("run test in setup namespaces: %v\n%s", err, output)
	}
	t.Logf("%s", output)
	return ns.User{}, false
}

// testCrun builds a real OCI bundle configuration inside the setup namespaces.
func testCrun(t *testing.T) (tools.Crun, tools.ContainerConfig, bool) {
	t.Helper()
	user, ready := inSandboxSupervisor(t)
	if !ready {
		return tools.Crun{}, tools.ContainerConfig{}, false
	}
	executable, err := exec.LookPath("crun")
	if err != nil {
		t.Skip("crun is required")
	}
	runtime, err := utils.NewAbsPath(executable)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("/usr/share/containers/seccomp.json"); os.IsNotExist(err) {
		t.Skip("missing the containers-common seccomp profile")
	}
	testExe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	directory := testTempDir(t)
	workspace := directory.Join("workspace")
	if _, err := workspace.MkdirAll(0o700); err != nil {
		t.Fatal(err)
	}
	params := rootfs.Params{Home: "/workspace", User: user}
	mounts, err := params.Generate()
	if err != nil {
		t.Fatal(err)
	}
	// These runtime tests exercise crun without starting pasta.
	delete(mounts, "/dev/net/tun")
	namespace, err := ns.NewNetNS()
	if err != nil {
		t.Fatal(err)
	}
	netns, err := os.Readlink(namespace.Path().String())
	if err != nil {
		t.Fatal(err)
	}
	status, err := os.ReadFile("/proc/self/status")
	if err != nil {
		t.Fatal(err)
	}
	_, filters, found := strings.Cut(string(status), "Seccomp_filters:\t")
	if !found {
		t.Fatal("missing seccomp filter count")
	}
	setupFilters, _, _ := strings.Cut(filters, "\n")
	launcher, err := utils.NewAbsPath(testExe)
	if err != nil {
		t.Fatal(err)
	}
	crun := tools.Crun{Executable: runtime}
	mounts[sandboxLauncherPath] = tools.Mount{Host: utils.Some(launcher)}
	mounts["/workspace"] = tools.Mount{Host: utils.Some(workspace), Writable: true}
	return crun, tools.ContainerConfig{
		Name:             tools.ContainerName("qwen-crun-test-" + strings.ToLower(rand.Text())),
		User:             user,
		NetNS:            namespace,
		Mounts:           mounts,
		WorkingDirectory: "/workspace",
		Environment: map[string]string{
			"PATH": "/usr/bin", "EXPECTED_UID": fmt.Sprint(user.UID), "EXPECTED_GID": fmt.Sprint(user.GID), "EXPECTED_NETNS": netns, "SETUP_FILTERS": setupFilters,
		},
	}, true
}

func TestRootNamespaceAttrsHighIDs(t *testing.T) {
	user := ns.User{UID: 1 << 31, GID: 1000}
	attrs, err := rootNamespaceAttrs(user, syscall.CLONE_NEWUSER)
	if strconv.IntSize == 32 {
		if err == nil {
			t.Fatal("accepted a UID too large for a signed 32-bit mapping")
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if got := attrs.UidMappings[0].HostID; int64(got) != int64(user.UID) {
		t.Fatalf("mapped UID = %d, want %d", got, user.UID)
	}
}

func testContainerInit(t *testing.T, config *tools.ContainerConfig, request cmdContainer) {
	t.Helper()
	input, err := openInternalRequest(cmdInternal{Container: utils.Some(request)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = input.Close() })
	config.ExtraFiles = []*os.File{input}
}

func TestCrunRunRequiresSetupUID(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires a nonzero effective UID")
	}
	crun := tools.Crun{Executable: "/missing-crun"}
	err := crun.Run(t.Context(), tools.ContainerConfig{}, []string{"/usr/bin/true"}, utils.None[tools.Stdio]())
	if err == nil || !strings.Contains(err.Error(), "requires effective UID 0 in the setup user namespace") {
		t.Fatalf("expected a setup UID error, got %v", err)
	}
}

func TestCrunWorkloadExitStatus(t *testing.T) {
	crun, config, ready := testCrun(t)
	if !ready {
		return
	}
	for _, test := range []struct {
		name, command string
		want          int
	}{
		{name: "success", command: "exit 0"},
		{name: "failure", command: "exit 23", want: 23},
		{name: "signal", command: "kill -TERM $$", want: 143},
		{name: "forwarded signal", command: `trap 'exit 42' TERM; kill -TERM 1; while :; do sleep 0.01; done`, want: 42},
	} {
		t.Run(test.name, func(t *testing.T) {
			cmd := []string{"/bin/bash", "-c", test.command}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			testContainerInit(t, &config, cmdContainer{Workload: utils.Some(mapSlice(cmd, func(arg string) commandArg { return commandArg(arg) }))})
			err := crun.Run(ctx, config, containerInitCommand(), utils.None[tools.Stdio]())
			if test.want == 0 {
				if err != nil {
					t.Fatalf("successful process returned %v", err)
				}
				return
			}
			if code, ok := exitCode(err); !ok || code != test.want {
				t.Fatalf("expected exit code %d, got %v", test.want, err)
			}
		})
	}
}

func TestCrunSandboxAndStdio(t *testing.T) {
	crun, config, ready := testCrun(t)
	if !ready {
		return
	}
	workspace := config.Mounts["/workspace"].Host.OrPanic("missing workspace host path")
	private := workspace.Join(".git")
	if _, err := private.MkdirAll(0o700); err != nil {
		t.Fatal(err)
	}
	config.Mounts["/workspace/.git"] = tools.Mount{Host: utils.Some(private)}
	config.Mounts["/opt/mount-probe"] = tools.Mount{Host: utils.Some(private)}
	config.Environment["HOME"] = "/workspace"
	hostConfig := testTempDir(t).Join("host, config")
	if err := os.WriteFile(hostConfig.String(), []byte("read-only configuration"), 0o600); err != nil {
		t.Fatal(err)
	}
	config.Mounts["/workspace/overlay"] = tools.Mount{Host: utils.Some(hostConfig)}
	config.Mounts["/workspace/inline"] = tools.Mount{File: utils.Some([]byte("inline configuration"))}
	config.Mounts["/workspace/empty"] = tools.Mount{File: utils.Some([]byte{}), Writable: true}
	config.Mounts["/etc/writable"] = tools.Mount{File: utils.Some([]byte("generated")), Writable: true}
	config.Mounts["/dev/net/probe"] = tools.Mount{Host: utils.Some[utils.AbsPath]("/dev/null"), Writable: true}

	newStream := func(name string) *os.File {
		t.Helper()
		file, err := os.Create(workspace.Join(name).String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = file.Close() })
		return file
	}
	input, output, diagnostics := newStream("stdin"), newStream("stdout"), newStream("stderr")
	if _, err := input.WriteString("input\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := input.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	cmd := []string{"/bin/bash", "-ec", `
[[ $(id -u) == "$EXPECTED_UID" && $(id -g) == "$EXPECTED_GID" ]]
[[ $(readlink /proc/self/ns/net) == "$EXPECTED_NETNS" ]]
[[ -d /sys/devices ]]
[[ $PPID == 1 ]]
grep -zFxq internal /proc/1/cmdline
[[ -d "$HOME/.qwen" ]]
printf settings > "$HOME/.qwen/settings.json"
[[ $(hostname) == qwen-box ]]
[[ $(umask) == 0077 ]]
grep -q $'^NoNewPrivs:\t1$' /proc/self/status
grep -q $'^Seccomp:\t2$' /proc/self/status
(( $(awk '$1 == "Seccomp_filters:" {print $2}' /proc/self/status) > SETUP_FILTERS ))
[[ $(grep -c $'^Cap[[:alpha:]]\{3\}:\t0000000000000000$' /proc/self/status) == 5 ]]
unshare --user --map-current-user --net true
[[ $PWD == /workspace && $(cat overlay) == "read-only configuration" ]]
[[ $(cat inline) == "inline configuration" && -f empty && ! -s empty ]]
printf writable > empty
[[ $(cat empty) == writable ]]
[[ -f /etc/hosts && -f /etc/hostname && -f /etc/passwd && -f /etc/group && -f /etc/resolv.conf ]]
[[ $(cat /etc/writable) == generated ]]
printf updated > /etc/writable
[[ $(cat /etc/writable) == updated ]]
[[ -d /opt/mount-probe ]]
[[ -c /dev/net/probe ]]
printf probe > /dev/net/probe
if touch /etc/write-probe 2>/dev/null || touch /workspace/.git/write-probe 2>/dev/null; then exit 1; fi
if (printf probe > /etc/hosts) 2>/dev/null; then exit 1; fi
if (printf probe > overlay) 2>/dev/null; then exit 1; fi
if (printf probe > inline) 2>/dev/null; then exit 1; fi
touch /tmp/write-probe /run/write-probe /dev/shm/write-probe /workspace/result
read -r line
printf '%s' "$line"
printf diagnostic >&2
`}
	stdio := utils.Some(tools.Stdio{Stdin: input, Stdout: output, Stderr: diagnostics})
	testContainerInit(t, &config, cmdContainer{Workload: utils.Some(mapSlice(cmd, func(arg string) commandArg { return commandArg(arg) })), PrepareQwen: true})
	if err := crun.Run(t.Context(), config, containerInitCommand(), stdio); err != nil {
		data, _ := os.ReadFile(diagnostics.Name())
		t.Fatalf("run crun: %v\n%s", err, data)
	}
	for _, stream := range []struct {
		file *os.File
		want string
	}{
		{output, "input"}, {diagnostics, "diagnostic"},
	} {
		data, err := os.ReadFile(stream.file.Name())
		if err != nil || string(data) != stream.want {
			t.Errorf("%s = %q, %v, want %q", stream.file.Name(), data, err, stream.want)
		}
	}
	if data, err := os.ReadFile(workspace.Join(".qwen/settings.json").String()); err != nil || string(data) != "settings" {
		t.Fatalf("Qwen configuration did not persist: %q, %v", data, err)
	}
	result, err := workspace.Join("result").Lstat()
	if err != nil {
		t.Fatal(err)
	}
	if stat := result.Sys().(*syscall.Stat_t); stat.Uid != 0 || stat.Gid != 0 {
		t.Fatalf("workspace write owner in setup namespace = %d:%d, want 0:0", stat.Uid, stat.Gid)
	}
}

func TestCrunCancellationRemovesContainer(t *testing.T) {
	crun, config, ready := testCrun(t)
	if !ready {
		return
	}
	for _, test := range []struct{ name, prefix string }{
		{name: "terminates on SIGTERM"},
		{name: "requires forced deletion", prefix: "trap '' TERM; "},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := config
			config.Name += tools.ContainerName("-" + strconv.Itoa(len(test.prefix)))
			ready := config.Mounts["/workspace"].Host.OrPanic("missing workspace host path").Join("ready")
			t.Cleanup(func() { _ = os.Remove(ready.String()) })
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			var bundle string
			var pid int
			cmd := []string{"/bin/bash", "-c", test.prefix + "touch ready; exec sleep 30"}
			testContainerInit(t, &config, cmdContainer{Workload: utils.Some(mapSlice(cmd, func(arg string) commandArg { return commandArg(arg) }))})
			err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
				s.SpawnBg(func() error {
					for {
						if _, err := ready.Lstat(); err == nil {
							break
						} else if !os.IsNotExist(err) {
							return err
						}
						if err := utils.Sleep(ctx, 10*time.Millisecond); err != nil {
							return err
						}
					}
					paths, err := filepath.Glob("/tmp/qwen-box-crun-*/state/" + string(config.Name) + "/status")
					if err != nil || len(paths) != 1 {
						return fmt.Errorf("locate crun state: %v (%v)", paths, err)
					}
					data, err := os.ReadFile(paths[0])
					if err != nil {
						return err
					}
					var state struct{ PID int }
					if err := json.Unmarshal(data, &state); err != nil {
						return err
					}
					pid = state.PID
					bundle = filepath.Dir(filepath.Dir(filepath.Dir(paths[0])))
					if _, err := os.Stat(filepath.Join(bundle, "rootfs", "etc", "hosts")); err != nil {
						return fmt.Errorf("Stat(bundle rootfs/etc/hosts): %w", err)
					}
					cancel()
					return nil
				})
				return crun.Run(ctx, config, containerInitCommand(), utils.None[tools.Stdio]())
			})
			if !errors.Is(err, context.Canceled) || pid <= 0 {
				t.Fatalf("unexpected cancellation: %v, workload PID %d", err, pid)
			}
			if _, err := os.Stat(bundle); !os.IsNotExist(err) {
				t.Errorf("OCI bundle %s still exists: %v", bundle, err)
			}
			// Forced deletion sends SIGKILL. The host can finish reaping PID 1
			// shortly after crun has removed its runtime state.
			reapDeadline := time.Now().Add(time.Second)
			for {
				err := unix.Kill(pid, 0)
				if errors.Is(err, unix.ESRCH) {
					break
				}
				if err != nil || time.Now().After(reapDeadline) {
					t.Fatalf("container init %d did not disappear: %v", pid, err)
				}
				if err := utils.Sleep(t.Context(), 10*time.Millisecond); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestCrunInteractiveTerminal(t *testing.T) {
	crun, config, ready := testCrun(t)
	if !ready {
		return
	}
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	fd := int(master.Fd())
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	pty, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", pty), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer slave.Close()
	if _, err := master.WriteString("interactive input\n"); err != nil {
		t.Fatal(err)
	}
	stdio := utils.Some(tools.Stdio{Stdin: slave, Stdout: slave, Stderr: slave})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := []string{"/bin/bash", "-ec", `
[[ -t 0 && -t 1 && -t 2 ]]
[[ ! -e /proc/$$/fd/3 ]]
[[ $1 == $'\xff raw argument' ]]
read -r _ _ _ _ pgrp _ _ foreground _ < "/proc/$$/stat"
[[ $pgrp == "$foreground" ]]
read -r line
printf '%s' "$line" > result
`, "pty-probe", "\xff raw argument"}
	testContainerInit(t, &config, cmdContainer{Workload: utils.Some(mapSlice(cmd, func(arg string) commandArg { return commandArg(arg) }))})
	if err := crun.Run(ctx, config, containerInitCommand(), stdio); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(config.Mounts["/workspace"].Host.OrPanic("missing workspace host path").Join("result").String()); err != nil || string(data) != "interactive input" {
		t.Fatalf("interactive input = %q, %v", data, err)
	}
}

func TestCrunInitReapsOrphan(t *testing.T) {
	crun, config, ready := testCrun(t)
	if !ready {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := []string{"/bin/bash", "-ec", `
orphan=$(bash -c 'bash -c "while [[ ! -e /workspace/release ]]; do sleep 0.01; done" </dev/null >/dev/null 2>&1 & echo "$!"')
grep -q $'^PPid:\t1$' "/proc/$orphan/status"
touch /workspace/release
while [[ -e "/proc/$orphan" ]]; do sleep 0.01; done
`}
	testContainerInit(t, &config, cmdContainer{Workload: utils.Some(mapSlice(cmd, func(arg string) commandArg { return commandArg(arg) }))})
	if err := crun.Run(ctx, config, containerInitCommand(), utils.None[tools.Stdio]()); err != nil {
		t.Fatalf("orphan was not adopted and reaped: %v", err)
	}
}
