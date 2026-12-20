package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFindProjectRoot(t *testing.T) {
	home := t.TempDir()
	project := filepath.Join(home, "project")
	child := filepath.Join(project, "nested")
	if err := os.MkdirAll(child, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := func(dir string) {
		t.Helper()
		if err := os.Mkdir(filepath.Join(dir, ".git"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := findProjectRoot("/"); err == nil {
		t.Fatal("accepted filesystem root")
	}
	marker(home)
	for _, cwd := range []string{home, child} {
		if root, err := findProjectRoot(cwd); err != nil || root != home {
			t.Fatalf("home Git marker from %q: got %q, %v", cwd, root, err)
		}
	}
	marker(project)
	if root, err := findProjectRoot(child); err != nil || root != project {
		t.Fatalf("got %q, %v", root, err)
	}
	marker(child)
	if root, err := findProjectRoot(child); err != nil || root != child {
		t.Fatalf("nearest marker: %q, %v", root, err)
	}
	if err := os.Remove(filepath.Join(child, ".git")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing-target", filepath.Join(child, ".git")); err != nil {
		t.Fatal(err)
	}
	if _, err := findProjectRoot(child); err == nil {
		t.Fatal("accepted dangling symlink or skipped invalid marker")
	}
}

func TestFindProjectRootWithGitFile(t *testing.T) {
	home := t.TempDir()
	project := filepath.Join(home, "project")
	child := filepath.Join(project, "nested")
	if err := os.MkdirAll(child, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, ".git"), []byte("gitdir: /other/repo/.git/worktrees/project\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if root, err := findProjectRoot(child); err != nil || root != project {
		t.Fatalf("Git file root: %q, %v", root, err)
	}
}

func TestRejectGitMarkerSymlinkToDirectory(t *testing.T) {
	home := t.TempDir()
	project := filepath.Join(home, "project")
	if err := os.Mkdir(project, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(home, filepath.Join(project, ".git")); err != nil {
		t.Fatal(err)
	}
	if _, err := findProjectRoot(project); err == nil {
		t.Fatal("accepted symlink to directory")
	}
}

func TestInsideUsesPathBoundaries(t *testing.T) {
	for _, test := range []struct {
		path, parent string
		want         bool
	}{
		{"/work", "/work", true}, {"/work/sub", "/work", true},
		{"/work-other", "/work", false}, {"/work/../outside", "/work", false},
	} {
		if got := inside(test.path, test.parent); got != test.want {
			t.Errorf("inside(%q,%q) = %v", test.path, test.parent, got)
		}
	}
}

func TestEnvironmentAllowlist(t *testing.T) {
	const unrelated = "QWEN_BOX_TEST_UNRELATED"
	for name, value := range map[string]string{
		"HOME":    "/different-home",
		"PATH":    "/untrusted",
		unrelated: "host value",
	} {
		t.Setenv(name, value)
	}
	t.Setenv("TERM", "")
	if err := os.Unsetenv("TERM"); err != nil {
		t.Fatal(err)
	}
	env := (Config{Home: "/host"}).Environment()
	if env["HOME"] != "/host" || env["PATH"] != "/usr/bin" || env["TERM"] != "xterm-256color" {
		t.Fatal("sandbox paths or defaults were not applied")
	}
	if _, ok := env[unrelated]; ok {
		t.Errorf("unexpected environment key %s", unrelated)
	}
}
