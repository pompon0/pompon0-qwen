package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pompon0/pompon0-qwen/tools"
	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/scope"
)

// runPodmanTestInSetupNamespace lets the test exercise Run under the launcher's UID mapping.
func runPodmanTestInSetupNamespace(t *testing.T) bool {
	t.Helper()
	if os.Geteuid() == 0 {
		return true
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), executable, "-test.run=^"+regexp.QuoteMeta(t.Name())+"$", "-test.v")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
	}
	output, err := cmd.CombinedOutput()
	if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
		t.Skipf("cannot create the setup user namespace: %v", err)
	}
	if err != nil {
		t.Fatalf("run Podman test in setup user namespace: %v\n%s", err, output)
	}
	return false
}

func TestPodmanRunRequiresSetupUID(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires a nonzero effective UID")
	}
	podman := tools.Podman{Executable: "/missing-podman"}
	err := podman.Run(t.Context(), tools.ContainerConfig{}, []string{"/usr/bin/true"}, utils.None[tools.Stdio]())
	if err == nil || !strings.Contains(err.Error(), "requires effective UID 0 in the setup user namespace") {
		t.Fatalf("expected a setup UID error, got %v", err)
	}
}

func fakePodman(t *testing.T) (tools.Podman, tools.ContainerConfig, utils.AbsPath) {
	t.Helper()
	directory := testTempDir(t)
	executable := directory.Join("podman-fixture")
	const script = `#!/bin/bash
set -eu
fixture_dir="${0%/*}"
[[ $XDG_RUNTIME_DIR == /tmp/qwen-box-podman-* && -d $XDG_RUNTIME_DIR ]]
[[ $TMPDIR == "$XDG_RUNTIME_DIR" ]]
[[ $PODMAN_NO_PAUSE_PROCESS == 1 ]]
[[ $CONTAINERS_STORAGE_CONF == /dev/null ]]
[[ $1 == --remote=false && $2 == --runtime=crun && $3 == --cgroup-manager=cgroupfs && $4 == --storage-driver=vfs ]]
[[ $5 == --root && $6 == "$XDG_RUNTIME_DIR/storage" && $7 == --runroot && $8 == "$XDG_RUNTIME_DIR/runroot" ]]
[[ $9 == --tmpdir && ${10} == "$XDG_RUNTIME_DIR/libpod/tmp" ]]
shift 10
case "$1" in
 run)
  printf '%s' "$XDG_RUNTIME_DIR" > "$fixture_dir/runtime-dir"
  printf '%s\n' "$@" > "$fixture_dir/run-args"
  while [[ $1 != -- ]]; do shift; done
  shift 2
  exec "$@" ;;
 rm)
  [[ $(< "$fixture_dir/runtime-dir") == "$XDG_RUNTIME_DIR" ]]
  touch "$fixture_dir/removed" ;;
 *) exit 9 ;;
esac
`
	if err := os.WriteFile(executable.String(), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	podman := tools.Podman{Executable: executable, User: tools.PodmanUser{UID: os.Getuid(), GID: os.Getgid()}}
	return podman, tools.ContainerConfig{Name: "test-sandbox", RootFS: directory.Join("rootfs")}, directory
}

func verifyPodmanCleanup(t *testing.T, directory utils.AbsPath) {
	t.Helper()
	if _, err := os.Stat(directory.Join("removed").String()); err != nil {
		t.Fatal("container was not removed", err)
	}
	path, err := os.ReadFile(directory.Join("runtime-dir").String())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(string(path)); !os.IsNotExist(err) {
		t.Fatalf("Podman runtime directory still exists: %q, %v", path, err)
	}
}

func TestPodmanCancellationRemovesContainer(t *testing.T) {
	if !runPodmanTestInSetupNamespace(t) {
		return
	}
	for _, test := range []struct {
		name, prefix string
	}{
		{name: "terminates on SIGTERM"},
		{name: "requires SIGKILL", prefix: "trap '' TERM; "},
	} {
		t.Run(test.name, func(t *testing.T) {
			podman, container, directory := fakePodman(t)
			pidPath := directory.Join("workload.pid")
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
				s.SpawnBg(func() error {
					if err := utils.WaitFor(ctx, 10*time.Millisecond, func() bool { _, err := os.Stat(pidPath.String()); return err == nil }); err != nil {
						return err
					}
					cancel()
					return nil
				})
				cmd := []string{"/bin/bash", "-c", test.prefix + "echo $$ > '" + pidPath.String() + "'; exec sleep 30"}
				return workloadStatus(ctx, podman.Run(ctx, container, cmd, utils.None[tools.Stdio]()))
			})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("unexpected cancellation: %v", err)
			}
			verifyPodmanCleanup(t, directory)
			data, err := os.ReadFile(pidPath.String())
			if err != nil {
				t.Fatal(err)
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
			if err != nil {
				t.Fatal(err)
			}
			if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
				t.Fatalf("attached process was not reaped: %v", err)
			}
		})
	}
}

func TestPodmanWorkloadExitStatus(t *testing.T) {
	if !runPodmanTestInSetupNamespace(t) {
		return
	}
	for _, test := range []struct {
		name, command string
		want          int
	}{
		{name: "success", command: "exit 0", want: 0},
		{name: "failure", command: "exit 23", want: 23},
		{name: "signal", command: "kill -TERM $$", want: 143},
	} {
		t.Run(test.name, func(t *testing.T) {
			podman, container, directory := fakePodman(t)
			cmd := []string{"/bin/bash", "-c", test.command}
			err := workloadStatus(t.Context(), podman.Run(t.Context(), container, cmd, utils.None[tools.Stdio]()))
			verifyPodmanCleanup(t, directory)
			args, readErr := os.ReadFile(directory.Join("run-args").String())
			if readErr != nil {
				t.Fatal(readErr)
			}
			if strings.Contains(string(args), "\n--interactive\n") || strings.Contains(string(args), "\n--tty\n") {
				t.Fatal("unattended Podman run used terminal flags")
			}
			if test.want == 0 {
				if err != nil {
					t.Fatalf("successful process returned %v", err)
				}
				return
			}
			if exited, ok := errors.AsType[codeError](err); !ok || exited.exitCode() != test.want {
				t.Fatalf("expected codeError(%d), got %v", test.want, err)
			}
		})
	}
}

func TestPodmanRunUsesSuppliedStdio(t *testing.T) {
	if !runPodmanTestInSetupNamespace(t) {
		return
	}
	podman, container, directory := fakePodman(t)
	newStream := func(name string) *os.File {
		t.Helper()
		file, err := os.Create(directory.Join(name).String())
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
	cmd := []string{"/bin/bash", "-c", "read -r line && printf '%s' \"$line\" && printf diagnostic >&2"}
	stdio := utils.Some(tools.Stdio{Stdin: input, Stdout: output, Stderr: diagnostics})
	if err := podman.Run(t.Context(), container, cmd, stdio); err != nil {
		t.Fatal(err)
	}
	for _, stream := range []struct {
		file *os.File
		want string
	}{{output, "input"}, {diagnostics, "diagnostic"}} {
		data, err := os.ReadFile(stream.file.Name())
		if err != nil || string(data) != stream.want {
			t.Errorf("%s = %q, %v, want %q", stream.file.Name(), data, err, stream.want)
		}
	}
}
