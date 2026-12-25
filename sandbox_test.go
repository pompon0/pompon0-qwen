package main

import (
	"os"
	"strings"
	"testing"

	"github.com/pompon0/pompon0-qwen/tools"
)

func TestMinimalRootfs(t *testing.T) {
	directory := testTempDir(t)
	user := tools.ContainerUser{UID: os.Getuid(), GID: os.Getgid()}
	if err := writeRunFiles(directory, "/host/home", user, ModeQwen, nil); err != nil {
		t.Fatal(err)
	}
	root := directory.Join("rootfs")
	for _, name := range []string{
		"rootfs/etc/hosts",
		"rootfs/etc/hostname",
		"rootfs/etc/passwd",
		"rootfs/etc/group",
		"rootfs/etc/resolv.conf",
	} {
		path := directory.Join(name)
		if _, err := os.Stat(path.String()); err != nil {
			t.Fatalf("expected generated file %s: %v", path, err)
		}
	}
	for _, path := range []string{"host/home", "opt/qwen-code"} {
		if info, err := os.Stat(root.Join(path).String()); err != nil || !info.IsDir() {
			t.Fatalf("expected mount directory %s inside rootfs: %v", path, err)
		}
	}
	if _, err := os.Stat(root.Join("etc/nsswitch.conf").String()); !os.IsNotExist(err) {
		t.Fatalf("expected the sandbox to use libc's default lookup order: %v", err)
	}
	for _, name := range []string{"bin", "lib", "lib64"} {
		target, err := os.Readlink(root.Join(name).String())
		if err != nil || !strings.HasPrefix(target, "usr/") {
			t.Fatalf("%s: %q, %v", name, target, err)
		}
	}
	entries, err := os.ReadDir(root.Join("usr").String())
	if err != nil || len(entries) != 0 {
		t.Fatal("rootfs must not contain an OS installation")
	}
	if _, err := os.Stat(directory.Join("host-canary").String()); !os.IsNotExist(err) {
		t.Fatalf("normal launches must not create diagnostic files: %v", err)
	}
}

func TestHealthCheckCreatesHostCanary(t *testing.T) {
	directory := testTempDir(t)
	user := tools.ContainerUser{UID: os.Getuid(), GID: os.Getgid()}
	if err := writeRunFiles(directory, "/host/home", user, ModeHealthCheck, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(directory.Join("host-canary").String()); err != nil {
		t.Fatalf("diagnostics require a host canary: %v", err)
	}
	if _, err := os.Stat(directory.Join("rootfs/host-canary").String()); !os.IsNotExist(err) {
		t.Fatalf("host canary must stay outside the rootfs: %v", err)
	}
}
