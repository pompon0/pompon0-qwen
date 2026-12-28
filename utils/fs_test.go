package utils

import (
	"errors"
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

func TestResolveAbsPathWhitespace(t *testing.T) {
	root, err := ResolveAbsPath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := root.Join("with spaces")
	if err := os.WriteFile(path.String(), []byte("example"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := ResolveAbsPath(path.String()); err != nil || got != path {
		t.Fatalf("ResolveAbsPath(%q) = %q, %v", path, got, err)
	}
	for _, invalid := range []string{" " + path.String(), path.String() + " ", "\t~/directory", "relative\n", " ", ""} {
		if got, err := ResolveAbsPath(invalid); err == nil {
			t.Errorf("ResolveAbsPath(%q) = %q, want an error", invalid, got)
		}
	}
	if got, err := ResolveAbsPath(root.Join("missing /child").String()); err != nil || got != root.Join("missing /child") {
		t.Fatalf("ResolveAbsPath() with whitespace inside a missing suffix = %q, %v", got, err)
	}
}

func TestAbsPathJoinWhitespace(t *testing.T) {
	const root AbsPath = "/root"
	for _, invalid := range []string{" child", "child ", "\tchild", "child\n", " "} {
		if got := root.Join(invalid); got != "" {
			t.Errorf("Join(%q) = %q, want an unset path", invalid, got)
		}
	}
	if got := root.Join("with spaces"); got != "/root/with spaces" {
		t.Errorf("Join() with internal spaces = %q", got)
	}
}

func TestResolveAbsPathResolvesSymlinks(t *testing.T) {
	root, err := ResolveAbsPath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	target := root.Join("real/sub")
	if _, err := target.MkdirAll(0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", root.Join("alias").String()); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("sub", root.Join("real/link").String()); err != nil {
		t.Fatal(err)
	}
	if got, err := ResolveAbsPath(root.Join("alias/link").String()); err != nil || got != target {
		t.Fatalf("ResolveAbsPath() = %q, %v, want %q", got, err, target)
	}
	if got, err := ResolveAbsPath(root.Join("alias/missing/child").String()); err != nil || got != root.Join("real/missing/child") {
		t.Fatalf("ResolveAbsPath() with a missing suffix = %q, %v", got, err)
	}
	t.Chdir(root.String())
	t.Setenv("HOME", root.String())
	for _, path := range []string{"alias/link", "~/alias/link"} {
		if got, err := ResolveAbsPath(path); err != nil || got != target {
			t.Errorf("ResolveAbsPath(%q) = %q, %v, want %q", path, got, err, target)
		}
	}
	if got, err := ResolveAbsPath("alias/link/.."); err != nil || got != root.Join("real") {
		t.Fatalf("ResolveAbsPath() with a symlink followed by .. = %q, %v", got, err)
	}
	if err := os.Symlink("missing", root.Join("dangling").String()); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveAbsPath("dangling/child"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ResolveAbsPath() through a dangling symlink returned %v", err)
	}
}

func TestGetwdResolvesSymlinks(t *testing.T) {
	target, err := ResolveAbsPath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	link := target.Join("link")
	if err := os.Symlink(target.String(), link.String()); err != nil {
		t.Fatal(err)
	}
	t.Chdir(link.String())
	t.Setenv("PWD", link.String())
	if cwd, err := Getwd(); err != nil || cwd != target {
		t.Fatalf("Getwd() = %q, %v, want %q", cwd, err, target)
	}
}

func TestMkdirAllRejectsSymlinkParent(t *testing.T) {
	target, err := ResolveAbsPath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	link := target.Join("link")
	if err := os.Symlink(target.String(), link.String()); err != nil {
		t.Fatal(err)
	}
	want := target.Join("new/child")
	if _, err := link.Join("new/child").MkdirAll(0o700); !errors.Is(err, unix.ELOOP) {
		t.Fatalf("MkdirAll() through a symlink = %v, want ELOOP", err)
	}
	if _, err := want.Lstat(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("MkdirAll() through a symlink created %q: %v", want, err)
	}
}

func TestAbsPathFileOperationsRejectSymlinkTraversal(t *testing.T) {
	root, err := ResolveAbsPath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := root.Join("dir")
	if err := dir.Mkdir(0o700); err != nil {
		t.Fatal(err)
	}
	if err := dir.Mkdir(0o700); !errors.Is(err, os.ErrExist) {
		t.Errorf("Mkdir(existing directory) = %v, want EEXIST", err)
	}
	if err := root.Join("missing/child").Mkdir(0o700); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Mkdir(missing parent) = %v, want ENOENT", err)
	}
	if err := os.WriteFile(dir.Join("file").String(), []byte("contents"), 0o600); err != nil {
		t.Fatal(err)
	}
	dirLink := root.Join("dir-link")
	fileLink := root.Join("file-link")
	if err := os.Symlink("dir", dirLink.String()); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("dir/file", fileLink.String()); err != nil {
		t.Fatal(err)
	}
	if err := dirLink.Join("child").Mkdir(0o700); !errors.Is(err, unix.ELOOP) {
		t.Errorf("Mkdir(symlinked parent) = %v, want ELOOP", err)
	}

	for _, path := range []AbsPath{fileLink, dirLink.Join("file")} {
		if _, err := path.ReadFile(); !errors.Is(err, unix.ELOOP) {
			t.Errorf("ReadFile(%q) = %v, want ELOOP", path, err)
		}
	}
	if _, err := dirLink.Join("file").Lstat(); !errors.Is(err, unix.ELOOP) {
		t.Errorf("Lstat() through a symlink = %v, want ELOOP", err)
	}
	if info, err := fileLink.Lstat(); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Errorf("Lstat() of a symlink = %v, %v", info, err)
	}
	if opened, err := dirLink.OpenRoot(); !errors.Is(err, unix.ELOOP) {
		if err == nil {
			opened.Close()
		}
		t.Errorf("OpenRoot() through a symlink = %v, want ELOOP", err)
	}
	opened, err := dir.OpenRoot()
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	if data, err := opened.ReadFile("file"); err != nil || string(data) != "contents" {
		t.Errorf("ReadFile() in opened root = %q, %v", data, err)
	}
}

func TestUserHomeDir(t *testing.T) {
	target, err := ResolveAbsPath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	link := target.Join("home")
	if err := os.Symlink(target.String(), link.String()); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", link.String())
	if got, err := UserHomeDir(); err != nil || got != target {
		t.Fatalf("UserHomeDir() = %q, %v, want %q", got, err, target)
	}
	t.Setenv("HOME", link.Join("missing").String())
	if got, err := UserHomeDir(); got != "" || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("UserHomeDir() for missing home = %q, %v, want empty and ErrNotExist", got, err)
	}
}
