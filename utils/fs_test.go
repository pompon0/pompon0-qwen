package utils

import (
	"errors"
	"os"
	"testing"
)

func TestNewAbsPathResolvesSymlinks(t *testing.T) {
	root, err := NewAbsPath(t.TempDir())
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
	if got, err := NewAbsPath(root.Join("alias/link").String()); err != nil || got != target {
		t.Fatalf("NewAbsPath() = %q, %v, want %q", got, err, target)
	}
	if _, err := NewAbsPath(root.Join("alias/missing").String()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("NewAbsPath() for a missing path returned %v", err)
	}
	if _, err := NewAbsPath("alias/link"); err == nil {
		t.Fatal("NewAbsPath() accepted a relative path")
	}
}

func TestGetwdResolvesSymlinks(t *testing.T) {
	target, err := NewAbsPath(t.TempDir())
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

func TestMkdirAllResolvesSymlinkParent(t *testing.T) {
	target, err := NewAbsPath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	link := target.Join("link")
	if err := os.Symlink(target.String(), link.String()); err != nil {
		t.Fatal(err)
	}
	want := target.Join("new/child")
	if got, err := link.Join("new/child").MkdirAll(0o700); err != nil || got != want {
		t.Fatalf("MkdirAll() = %q, %v, want %q", got, err, want)
	}
}

func TestUserHomeDir(t *testing.T) {
	target, err := NewAbsPath(t.TempDir())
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
