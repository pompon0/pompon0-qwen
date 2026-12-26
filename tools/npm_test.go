package tools

import (
	"os"
	"testing"

	"github.com/pompon0/pompon0-qwen/utils"
)

func testTempDir(t *testing.T) utils.AbsPath {
	t.Helper()
	path, err := utils.ResolveAbsPath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func TestNPMInstallationFromEntryPoint(t *testing.T) {
	const bin = "example-tool"
	const binPath = npmBinDirectory + "/" + bin
	cache := testTempDir(t)
	installation := cache.Join("_npx/release")
	packageDir := installation.Join("node_modules/@example/tool")
	if _, err := packageDir.MkdirAll(0o700); err != nil {
		t.Fatal(err)
	}
	executable := packageDir.Join("cli.js")
	if err := os.WriteFile(executable.String(), []byte("#!/usr/bin/node\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	entryPoint := installation.Join(binPath)
	binDir, ok := entryPoint.Dir()
	if !ok {
		t.Fatal("npm entry point must have a parent directory")
	}
	if _, err := binDir.MkdirAll(0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../@example/tool/cli.js", entryPoint.String()); err != nil {
		t.Fatal(err)
	}
	cacheLink := testTempDir(t).Join("cache")
	if err := os.Symlink(cache.String(), cacheLink.String()); err != nil {
		t.Fatal(err)
	}
	want := NPMInstallation{Directory: installation, EntryPoint: binPath}
	for _, path := range []utils.AbsPath{entryPoint, cacheLink.Join("_npx/release").Join(binPath)} {
		if got, err := npmInstallationFromEntryPoint(cache, path.String(), bin); err != nil || got != want {
			t.Fatalf("npm installation for %q = %+v, %v, want %+v", path, got, err, want)
		}
	}

	alias := cache.Join("_npx/alias")
	if err := os.Symlink(installation.String(), alias.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := npmInstallationFromEntryPoint(cache, alias.Join(binPath).String(), bin); err == nil {
		t.Fatal("accepted a symlink in place of the host cache installation")
	}
	otherNpx := testTempDir(t).Join("_npx")
	if _, err := otherNpx.MkdirAll(0o700); err != nil {
		t.Fatal(err)
	}
	otherInstallation := otherNpx.Join("release")
	if err := os.Symlink(installation.String(), otherInstallation.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := npmInstallationFromEntryPoint(cache, otherInstallation.Join(binPath).String(), bin); err == nil {
		t.Fatal("accepted an entry point outside the host cache")
	}
	if _, err := npmInstallationFromEntryPoint(cache, "/example-tool", bin); err == nil {
		t.Fatal("accepted an entry point with too few parent directories")
	}
}
