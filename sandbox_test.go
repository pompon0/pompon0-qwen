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
	params := rootfs.Params{Home: "/host/home", User: ns.GetUser()}
	mounts, err := params.Generate()
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[utils.AbsPath]tools.Mount{
		"/usr":         {Host: utils.Some[utils.AbsPath]("/usr")},
		"/dev/net/tun": {Host: utils.Some[utils.AbsPath]("/dev/net/tun"), Writable: true},
	} {
		got, ok := mounts[path]
		if !ok || got.Host != want.Host || got.Writable != want.Writable || got.File.IsPresent() || got.Symlink.IsPresent() {
			t.Errorf("mount %s = %+v, want %+v", path, got, want)
		}
	}
	for _, path := range []utils.AbsPath{"/etc/ssl/certs", "/etc/ca-certificates"} {
		_, err := os.Stat(path.String())
		mount, ok := mounts[path]
		if ok != (err == nil) || (ok && (mount.Host.Or("") != path || mount.Writable || mount.File.IsPresent() || mount.Symlink.IsPresent())) {
			t.Errorf("optional mount %s = %+v (present=%t), host stat error = %v", path, mount, ok, err)
		}
	}
	for _, path := range []utils.AbsPath{"/etc/hosts", "/etc/hostname", "/etc/passwd", "/etc/group", "/etc/resolv.conf"} {
		mount, ok := mounts[path]
		if !ok || !mount.File.IsPresent() || mount.Host.IsPresent() || mount.Symlink.IsPresent() || mount.Writable {
			t.Errorf("expected a read-only file at %s, got %+v", path, mount)
		}
	}
	if _, ok := mounts["/etc/nsswitch.conf"]; ok {
		t.Fatal("expected the sandbox to use libc's default lookup order")
	}
	for name, want := range map[utils.AbsPath]utils.AbsPath{"/bin": "/usr/bin", "/sbin": "/usr/bin", "/lib": "/usr/lib", "/lib64": "/usr/lib"} {
		entry := mounts[name]
		if entry.Symlink.Or("") != want || entry.Host.IsPresent() || entry.File.IsPresent() {
			t.Errorf("expected symlink %s to %q, got %+v", name, want, entry)
		}
	}
	if _, ok := mounts[params.Home]; ok {
		t.Fatal("the home mount is supplied by the launcher")
	}
}

func TestHealthCheckCreatesHostCanary(t *testing.T) {
	directory := testTempDir(t)
	canary, err := writeHostCanary(directory)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(canary.String()); err != nil {
		t.Fatalf("diagnostics require a host canary: %v", err)
	}
}
