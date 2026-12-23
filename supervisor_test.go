package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pompon0/pompon0-qwen/tools"
	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/scope"
)

func fakePodman(t *testing.T) (Config, utils.AbsPath) {
	t.Helper()
	directory := testTempDir(t)
	executable := directory.Join("podman-fixture")
	const script = `#!/bin/bash
set -eu
fixture_dir="${0%/*}"
[[ $XDG_RUNTIME_DIR == "$fixture_dir/podman" ]]
[[ $TMPDIR == "$XDG_RUNTIME_DIR" ]]
[[ $PODMAN_NO_PAUSE_PROCESS == 1 ]]
[[ $CONTAINERS_STORAGE_CONF == /dev/null ]]
[[ $1 == --remote=false && $2 == --runtime=crun && $3 == --cgroup-manager=cgroupfs && $4 == --storage-driver=vfs ]]
[[ $5 == --root && $6 == "$XDG_RUNTIME_DIR/storage" && $7 == --runroot && $8 == "$XDG_RUNTIME_DIR/runroot" ]]
[[ $9 == --tmpdir && ${10} == "$XDG_RUNTIME_DIR/libpod/tmp" ]]
shift 10
case "$1" in
 info) if [[ -f "$fixture_dir/rootful" ]]; then echo false; else echo true; fi ;;
 run) echo test-container ;;
 inspect) echo 123 ;;
 unshare)
  cat > "$fixture_dir/rules"
  if [[ -f "$fixture_dir/fail-network" ]]; then echo setup-failed >&2; exit 7; fi ;;
 exec)
  shift
  while [[ $1 == --* ]]; do shift; done
  shift
  exec "$@" ;;
 rm) touch "$fixture_dir/removed" ;;
 *) exit 9 ;;
esac
`
	if err := os.WriteFile(executable.String(), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	config := Config{
		Project:          directory.Join("project"),
		Home:             directory.Join("home"),
		WorkingDirectory: directory.Join("project"),
		Tools:            tools.Tools{Podman: executable},
	}
	for _, path := range []utils.AbsPath{config.Project.Join(".git"), config.sandboxHome(), directory.Join("qwen")} {
		if _, err := path.MkdirAll(0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := writeRunFiles(directory, config.Home, ModeQwen, nil); err != nil {
		t.Fatal(err)
	}
	return config, directory
}

func TestPodmanSetupBeforeWorkloadAndExitStatus(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "/another/runtime")
	config, directory := fakePodman(t)
	policy := NetworkPolicy{
		Blocked: localPrefixes,
		Allowed: []netip.AddrPort{netip.MustParseAddrPort("192.168.1.50:11434"), netip.MustParseAddrPort("[fd12::50]:8000")},
	}
	workload := []string{"/bin/bash", "-c", "test -f '" + directory.Join("rules").String() + "' || exit 99; exit 23"}
	err := runSandboxContainer(t.Context(), config, directory, directory.Join("qwen"), workload, policy)
	if code, ok := errors.AsType[codeError](err); !ok || code.exitCode() != 23 {
		t.Fatalf("expected workload status 23, got %v", err)
	}
	if _, err := os.Stat(directory.Join("removed").String()); err != nil {
		t.Fatal("container was not removed", err)
	}
	data, err := os.ReadFile(directory.Join("rules").String())
	if err != nil {
		t.Fatal(err)
	}
	var received NetworkPolicy
	if err := json.Unmarshal(data, &received); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(received.Blocked, policy.Blocked) || !slices.Equal(received.Allowed, policy.Allowed) {
		t.Fatalf("setup received a different policy: %+v", received)
	}
}

func TestPodmanSetupFailureDoesNotLaunchWorkload(t *testing.T) {
	config, directory := fakePodman(t)
	if err := os.WriteFile(directory.Join("fail-network").String(), []byte("fail"), 0o600); err != nil {
		t.Fatal(err)
	}
	marker := directory.Join("workload")
	err := runSandboxContainer(t.Context(), config, directory, directory.Join("qwen"), []string{"/usr/bin/touch", marker.String()}, NetworkPolicy{})
	if err == nil || !strings.Contains(err.Error(), "network setup") {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, err := os.Stat(marker.String()); !os.IsNotExist(err) {
		t.Fatal("workload ran before firewall setup")
	}
	if _, err := os.Stat(directory.Join("removed").String()); err != nil {
		t.Fatal("failed container was not removed", err)
	}
}

func TestPodmanCancellationRemovesContainer(t *testing.T) {
	for _, test := range []struct {
		name, prefix string
	}{
		{name: "terminates on SIGTERM"},
		{name: "requires SIGKILL", prefix: "trap '' TERM; "},
	} {
		t.Run(test.name, func(t *testing.T) {
			config, directory := fakePodman(t)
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
				workload := []string{"/bin/bash", "-c", test.prefix + "echo $$ > '" + pidPath.String() + "'; exec sleep 30"}
				return runSandboxContainer(ctx, config, directory, directory.Join("qwen"), workload, NetworkPolicy{})
			})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("unexpected cancellation: %v", err)
			}
			if _, err := os.Stat(directory.Join("removed").String()); err != nil {
				t.Fatal("canceled container was not removed", err)
			}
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
	for _, test := range []struct {
		name, command string
		want          int
	}{
		{name: "success", command: "exit 0", want: 0},
		{name: "failure", command: "exit 23", want: 23},
		{name: "signal", command: "kill -TERM $$", want: 143},
	} {
		t.Run(test.name, func(t *testing.T) {
			config, directory := fakePodman(t)
			err := runSandboxContainer(t.Context(), config, directory, directory.Join("qwen"), []string{"/bin/bash", "-c", test.command}, NetworkPolicy{})
			if _, err := os.Stat(directory.Join("removed").String()); err != nil {
				t.Fatal("container was not removed", err)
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
