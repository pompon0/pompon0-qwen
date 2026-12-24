package tools

import (
	"encoding/csv"
	"slices"
	"strings"
	"testing"

	"github.com/pompon0/pompon0-qwen/utils"
)

func TestContainerConfigRunArguments(t *testing.T) {
	const project = "/host/project, with spaces"
	const settings = project + "/.git"
	sandbox := ContainerConfig{
		Name:             "test-sandbox",
		RootFS:           "/run-dir/rootfs",
		WorkingDirectory: project,
		Environment:      map[string]string{"HOME": "/host/home"},
		Mounts: map[utils.AbsPath]Mount{
			project:  {Source: project, Writable: true},
			settings: {Source: settings},
		},
	}
	cmd := []string{"/usr/bin/node", "/opt/qwen-code/node_modules/.bin/qwen"}
	args := sandbox.runArguments(PodmanUser{UID: 1000, GID: 1001}, cmd, []string{"--interactive"})
	for _, flag := range []string{"--rootfs", "--read-only", "--cgroups=disabled", "--cap-drop=all", "--security-opt=no-new-privileges", "--uidmap=1000:0:1", "--gidmap=1001:0:1", "--user=1000:1001", "--network=host", "--http-proxy=false", "--device=/dev/net/tun:/dev/net/tun:rw", "--no-hosts", "--no-hostname", "--dns=none", "--interactive"} {
		if !slices.Contains(args, flag) {
			t.Errorf("missing %s", flag)
		}
	}
	for _, argument := range args {
		if strings.Contains(argument, "--ipv4-only") || strings.Contains(argument, "--ipv6-only") {
			t.Fatal("sandbox must allow both IP families")
		}
	}
	for flag, value := range map[string]string{"--workdir": project, "--env": "HOME=/host/home"} {
		if i := slices.Index(args, flag); i < 0 || i+1 == len(args) || args[i+1] != value {
			t.Errorf("missing option %s %q", flag, value)
		}
	}
	wantCommand := append([]string{"--", sandbox.RootFS.String()}, cmd...)
	if len(args) < len(wantCommand) || !slices.Equal(args[len(args)-len(wantCommand):], wantCommand) {
		t.Fatalf("container must start the workload: %v", args)
	}

	var mounts [][]string
	for i, arg := range args {
		if arg == "--mount" {
			fields, err := csv.NewReader(strings.NewReader(args[i+1])).Read()
			if err != nil {
				t.Fatal(err)
			}
			mounts = append(mounts, fields)
		}
	}
	wantMounts := [][]string{
		{"type=bind", "src=" + project, "dst=" + project},
		{"type=bind", "src=" + settings, "dst=" + settings, "ro=true"},
	}
	if !slices.EqualFunc(mounts, wantMounts, slices.Equal[[]string]) {
		t.Fatalf("mounts = %v, want %v", mounts, wantMounts)
	}
}
