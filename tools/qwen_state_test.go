package tools

import (
	"os"
	"testing"
)

func TestPrepareQwenStateCreatesPrivateDirectory(t *testing.T) {
	sandbox := testTempDir(t)
	if err := PrepareQwenState(sandbox); err != nil {
		t.Fatal(err)
	}
	directory := sandbox.Join(".qwen")
	if info, err := os.Stat(directory.String()); err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("Qwen state directory: %v, %v", info, err)
	}
	if err := PrepareQwenState(sandbox); err != nil {
		t.Fatal(err)
	}
}

func TestQwenConfigPathsRejectsSymlinkDirectory(t *testing.T) {
	home := testTempDir(t)
	if err := os.Symlink(t.TempDir(), home.Join(".qwen").String()); err != nil {
		t.Fatal(err)
	}
	if _, err := QwenConfigPaths(home); err == nil {
		t.Fatal("accepted a symlink as the host Qwen configuration directory")
	}
}
