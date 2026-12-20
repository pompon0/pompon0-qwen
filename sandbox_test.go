package main

import (
	"encoding/csv"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/pompon0/pompon0-qwen/tools"
)

func TestPodmanPlan(t *testing.T) {
	config := Config{Project: "/host/project, with spaces", Home: t.TempDir(), WorkingDirectory: "/host/project, with spaces/sub", Tools: tools.Tools{Node: "/tools/node"}}
	if err := os.Mkdir(filepath.Join(config.Home, ".qwen"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(config.Home, ".qwen/settings.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []Mode{ModeQwen, ModeHealthCheck} {
		plan, err := buildSandbox(config, Args{Mode: mode, Version: "0.26.1", Arguments: []string{"--model", "local"}}, "/run-dir")
		if err != nil {
			t.Fatal(err)
		}
		for _, flag := range []string{"--rootfs", "--read-only", "--cgroups=disabled", "--cap-drop=all", "--security-opt=no-new-privileges", "--userns=keep-id", "--http-proxy=false", pastaNetwork, "--device=/dev/net/tun:/dev/net/tun:rw", "--no-hosts"} {
			if !slices.Contains(plan.RunArguments, flag) {
				t.Errorf("missing %s", flag)
			}
		}
		for _, argument := range plan.RunArguments {
			if strings.Contains(argument, "--ipv4-only") || strings.Contains(argument, "--ipv6-only") {
				t.Fatal("sandbox must allow both IP families")
			}
		}
		if !containsSequence(plan.RunArguments, []string{"--", "/run-dir/rootfs", "/usr/bin/sleep", "infinity"}) {
			t.Fatal("container must start only trusted sleep")
		}
		if !containsSequence(plan.RunArguments, []string{"--workdir", config.WorkingDirectory}) {
			t.Fatal("sandbox working directory must retain its host path")
		}
		mounts := map[string][]string{}
		for i, arg := range plan.RunArguments {
			if arg != "--mount" {
				continue
			}
			fields, err := csv.NewReader(strings.NewReader(plan.RunArguments[i+1])).Read()
			if err != nil {
				t.Fatal(err)
			}
			for _, field := range fields {
				if strings.HasPrefix(field, "dst=") {
					mounts[strings.TrimPrefix(field, "dst=")] = fields
				}
			}
		}
		if !slices.Contains(mounts[config.Project], "src="+config.Project) || slices.Contains(mounts[config.Project], "ro=true") {
			t.Fatal("project must remain writable with intact path")
		}
		if !slices.Contains(mounts[filepath.Join(config.Project, ".git")], "src="+filepath.Join(config.Project, ".git")) {
			t.Fatal("repository metadata must be mounted from the project")
		}
		for _, target := range []string{"/usr", "/etc/resolv.conf", tools.QwenInstallPath, filepath.Join(config.Project, ".git"), filepath.Join(config.Home, ".qwen/settings.json")} {
			if !slices.Contains(mounts[target], "ro=true") {
				t.Errorf("%s must be read-only", target)
			}
		}
		if _, mounted := mounts[config.Home]; mounted {
			t.Fatal("host home must not be mounted")
		}
		qwenMount := mounts[filepath.Join(config.Home, ".qwen")]
		if !slices.Contains(qwenMount, "src="+filepath.Join(config.Home, ".local/state/qwen-box")) || slices.Contains(qwenMount, "ro=true") {
			t.Fatal("Qwen runtime state must use a private writable directory")
		}
		cacheMount := mounts[filepath.Join(config.Home, ".cache")]
		if !slices.Contains(cacheMount, "src="+filepath.Join(config.Home, ".cache/qwen-box")) || slices.Contains(cacheMount, "ro=true") {
			t.Fatal("the full cache directory must use the writable launcher cache")
		}
		if !slices.Contains(mounts[sandboxLauncherPath], "ro=true") {
			t.Fatal("trusted launcher must be mounted read-only")
		}
		if !slices.Contains(mounts[tools.QwenInstallPath], "src=/run-dir/qwen") {
			t.Fatal("sandbox must mount the prepared Qwen installation")
		}
		if mode == ModeQwen {
			if !slices.Equal(plan.Workload, []string{config.Tools.Node, tools.QwenInstallPath + "/node_modules/.bin/qwen", "--model", "local"}) {
				t.Fatal(plan.Workload)
			}
		} else {
			if !slices.Equal(plan.Workload, []string{sandboxLauncherPath, string(ModeHealthCheckProbe), "/run-dir/host-canary"}) {
				t.Fatal(plan.Workload)
			}
		}
	}
}

func TestMinimalRootfs(t *testing.T) {
	directory := t.TempDir()
	if err := writeRunFiles(directory, "/host/home", ModeQwen, hostEntries{}); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(directory, "rootfs")
	for _, name := range []string{
		"rootfs/etc/hosts",
		"rootfs/etc/hostname",
		"rootfs/etc/passwd",
		"rootfs/etc/group",
		"resolv.conf",
	} {
		path := filepath.Join(directory, name)
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("expected generated file %s: %v", path, err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "etc/nsswitch.conf")); !os.IsNotExist(err) {
		t.Fatalf("expected the sandbox to use libc's default lookup order: %v", err)
	}
	for _, name := range []string{"bin", "lib", "lib64"} {
		target, err := os.Readlink(filepath.Join(root, name))
		if err != nil || !strings.HasPrefix(target, "usr/") {
			t.Fatalf("%s: %q, %v", name, target, err)
		}
	}
	entries, err := os.ReadDir(filepath.Join(root, "usr"))
	if err != nil || len(entries) != 0 {
		t.Fatal("rootfs must not contain an OS installation")
	}
	if _, err := os.Stat(filepath.Join(directory, "host-canary")); !os.IsNotExist(err) {
		t.Fatalf("normal launches must not create diagnostic files: %v", err)
	}
}

func TestHealthCheckCreatesHostCanary(t *testing.T) {
	directory := t.TempDir()
	if err := writeRunFiles(directory, "/host/home", ModeHealthCheck, hostEntries{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(directory, "host-canary")); err != nil {
		t.Fatalf("diagnostics require a host canary: %v", err)
	}
	if _, err := os.Stat(filepath.Join(directory, "rootfs/host-canary")); !os.IsNotExist(err) {
		t.Fatalf("host canary must stay outside the rootfs: %v", err)
	}
}

func containsSequence(haystack, needle []string) bool {
	for i := range len(haystack) - len(needle) + 1 {
		if slices.Equal(haystack[i:i+len(needle)], needle) {
			return true
		}
	}
	return false
}
