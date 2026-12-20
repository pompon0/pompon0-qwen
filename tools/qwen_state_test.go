package tools

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPrepareQwenStateCreatesPrivateDirectory(t *testing.T) {
	sandbox := t.TempDir()
	if err := PrepareQwenState(sandbox); err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(sandbox, ".qwen")
	if info, err := os.Stat(directory); err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("Qwen state directory: %v, %v", info, err)
	}
	if err := PrepareQwenState(sandbox); err != nil {
		t.Fatal(err)
	}
}

func TestQwenConfigPathsRejectsSymlinkDirectory(t *testing.T) {
	home := t.TempDir()
	if err := os.Symlink(t.TempDir(), filepath.Join(home, ".qwen")); err != nil {
		t.Fatal(err)
	}
	if _, err := QwenConfigPaths(home); err == nil {
		t.Fatal("accepted a symlink as the host Qwen configuration directory")
	}
}
