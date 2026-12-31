package launcher

import (
	"fmt"
	"os"
	"testing"

	"github.com/pompon0/pompon0-qwen/crun"
	"github.com/pompon0/pompon0-qwen/sandbox/rootfs"
	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/ns"
)

func testUsername(t *testing.T, user ns.User) ns.Username {
	t.Helper()
	name, err := user.LookupUsername()
	if err != nil {
		t.Fatal(err)
	}
	return name
}

func TestMinimalRootfs(t *testing.T) {
	user := ns.GetUser()
	username := testUsername(t, user)
	params := rootfs.Params{Home: "/host/home", User: user, Username: username}
	mounts, err := params.Generate()
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[utils.AbsPath]crun.Mount{
		"/usr": {Host: utils.Some[utils.AbsPath]("/usr")},
	} {
		got, ok := mounts[path]
		if !ok || got.Host != want.Host || got.Writable != want.Writable || got.File.IsPresent() || got.Symlink.IsPresent() {
			t.Errorf("mount %s = %+v, want %+v", path, got, want)
		}
	}
	for path, writable := range map[utils.AbsPath]bool{
		"/etc/ssl/certs":       false,
		"/etc/ca-certificates": false,
		"/dev/net/tun":         true,
	} {
		_, err := os.Stat(path.String())
		mount, ok := mounts[path]
		if ok != (err == nil) || (ok && (mount.Host.Or("") != path || mount.Writable != writable || mount.File.IsPresent() || mount.Symlink.IsPresent())) {
			t.Errorf("optional mount %s = %+v (present=%t), host stat error = %v", path, mount, ok, err)
		}
	}
	for _, path := range []utils.AbsPath{"/etc/hosts", "/etc/hostname", "/etc/passwd", "/etc/group", "/etc/resolv.conf"} {
		mount, ok := mounts[path]
		if !ok || !mount.File.IsPresent() || mount.Host.IsPresent() || mount.Symlink.IsPresent() || mount.Writable {
			t.Errorf("expected a read-only file at %s, got %+v", path, mount)
		}
	}
	for path, want := range map[utils.AbsPath]string{
		"/etc/passwd": fmt.Sprintf("%s:x:%d:%d::/host/home:/usr/bin/bash\n", username, user.UID, user.GID),
		"/etc/group":  fmt.Sprintf("%s:x:%d:\n", username, user.GID),
	} {
		if got := string(mounts[path].File.Or(nil)); got != want {
			t.Errorf("%s = %q, want %q", path, got, want)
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
