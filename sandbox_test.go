package main

import (
	"os"
	"testing"

	"github.com/pompon0/pompon0-qwen/sandbox/rootfs"
	"github.com/pompon0/pompon0-qwen/tools"
	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/ns"
)

func TestMinimalRootfs(t *testing.T) {
	directory := testTempDir(t)
	user := ns.GetUser()
	root := directory.Join("rootfs")
	params := rootfs.Params{Root: root, Home: "/host/home", UID: user.UID, GID: user.GID}
	mounts, err := params.Generate()
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[utils.AbsPath]tools.Mount{
		"/usr":         {Host: "/usr"},
		"/dev/net/tun": {Host: "/dev/net/tun", Writable: true},
	} {
		if got, ok := mounts[path]; !ok || got != want {
			t.Errorf("mount %s = %+v, want %+v", path, got, want)
		}
	}
	for _, path := range []utils.AbsPath{"/etc/ssl/certs", "/etc/ca-certificates"} {
		_, err := os.Stat(path.String())
		mount, ok := mounts[path]
		if ok != (err == nil) || (ok && mount != (tools.Mount{Host: path})) {
			t.Errorf("optional mount %s = %+v (present=%t), host stat error = %v", path, mount, ok, err)
		}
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
	for _, name := range []string{"proc", "sys", "tmp", "run"} {
		entries, err := os.ReadDir(root.Join(name).String())
		if err != nil || len(entries) != 0 {
			t.Fatalf("expected empty mount directory %s: %v, %v", name, entries, err)
		}
	}
	for _, name := range []string{"proc.empty", "usr.read", "dev/net/tun.write", "etc/ca-certificates.read", "etc/ssl/certs.read"} {
		if _, err := os.Lstat(root.Join(name).String()); !os.IsNotExist(err) {
			t.Errorf("marker %s must stay in the source tree: %v", name, err)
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
	if _, err := params.Generate(); err != nil {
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
