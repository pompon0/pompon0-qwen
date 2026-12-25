package main

import (
	"os"
	"testing"

	"github.com/pompon0/pompon0-qwen/sandbox/rootfs"
	"github.com/pompon0/pompon0-qwen/utils/ns"
)

func TestMinimalRootfs(t *testing.T) {
	directory := testTempDir(t)
	user := ns.GetUser()
	root := directory.Join("rootfs")
	params := rootfs.Params{Root: root, Home: "/host/home", UID: user.UID, GID: user.GID}
	if err := params.Generate(); err != nil {
		t.Fatal(err)
	}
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
	if info, err := os.Stat(root.Join("host/home").String()); err != nil || !info.IsDir() {
		t.Fatalf("expected home mount directory inside rootfs: %v", err)
	}
	if _, err := os.Stat(root.Join("etc/nsswitch.conf").String()); !os.IsNotExist(err) {
		t.Fatalf("expected the sandbox to use libc's default lookup order: %v", err)
	}
	for name, want := range map[string]string{"bin": "usr/bin", "sbin": "usr/bin", "lib": "usr/lib", "lib64": "usr/lib"} {
		target, err := os.Readlink(root.Join(name).String())
		if err != nil || target != want {
			t.Fatalf("%s: %q, %v, want symlink to %q", name, target, err, want)
		}
		if _, err := os.Lstat(root.Join(name + ".symlink").String()); !os.IsNotExist(err) {
			t.Fatalf("symlink descriptor %s must stay in the source tree: %v", name, err)
		}
	}
	for _, name := range []string{"usr", "dev", "proc", "sys", "tmp", "run"} {
		entries, err := os.ReadDir(root.Join(name).String())
		if err != nil || len(entries) != 0 {
			t.Fatalf("expected empty mount directory %s: %v, %v", name, entries, err)
		}
	}
	if _, err := os.Stat(directory.Join("host-canary").String()); !os.IsNotExist(err) {
		t.Fatalf("normal launches must not create diagnostic files: %v", err)
	}
}

func TestHealthCheckCreatesHostCanary(t *testing.T) {
	directory := testTempDir(t)
	user := ns.GetUser()
	params := rootfs.Params{Root: directory.Join("rootfs"), Home: "/host/home", UID: user.UID, GID: user.GID}
	if err := params.Generate(); err != nil {
		t.Fatal(err)
	}
	canary, err := writeHostCanary(directory)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(canary.String()); err != nil {
		t.Fatalf("diagnostics require a host canary: %v", err)
	}
	if _, err := os.Stat(directory.Join("rootfs/host-canary").String()); !os.IsNotExist(err) {
		t.Fatalf("host canary must stay outside the rootfs: %v", err)
	}
}
