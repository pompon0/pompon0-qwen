package tools

import (
	"os"
	"path/filepath"
	"testing"
)

func TestQwenInstallationFromEntryPoint(t *testing.T) {
	cache := t.TempDir()
	installation := filepath.Join(cache, "_npx", "release")
	executable := filepath.Join(installation, "node_modules/@qwen-code/qwen-code/cli.js")
	if err := os.MkdirAll(filepath.Dir(executable), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(executable, []byte("#!/usr/bin/node\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	entryPoint := filepath.Join(installation, qwenEntryPoint)
	if err := os.MkdirAll(filepath.Dir(entryPoint), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../@qwen-code/qwen-code/cli.js", entryPoint); err != nil {
		t.Fatal(err)
	}
	if got, err := qwenInstallationFromEntryPoint(cache, entryPoint); err != nil || got != installation {
		t.Fatalf("Qwen installation = %q, %v, want %q", got, err, installation)
	}

	alias := filepath.Join(cache, "_npx", "alias")
	if err := os.Symlink(installation, alias); err != nil {
		t.Fatal(err)
	}
	if _, err := qwenInstallationFromEntryPoint(cache, filepath.Join(alias, qwenEntryPoint)); err == nil {
		t.Fatal("accepted a symlink in place of the host cache installation")
	}
	if _, err := qwenInstallationFromEntryPoint(cache, filepath.Join(t.TempDir(), qwenEntryPoint)); err == nil {
		t.Fatal("accepted an entry point outside the host cache")
	}
}
