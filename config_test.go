package main

import (
	"os"
	"testing"

	"github.com/pompon0/pompon0-qwen/utils"
)

func testTempDir(t *testing.T) utils.AbsPath {
	t.Helper()
	path, err := utils.NewAbsPath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func TestFindProjectRoot(t *testing.T) {
	home := testTempDir(t)
	project := home.Join("project")
	child := project.Join("nested")
	if _, err := child.MkdirAll(0o700); err != nil {
		t.Fatal(err)
	}
	marker := func(dir utils.AbsPath) {
		t.Helper()
		if err := os.Mkdir(dir.Join(".git").String(), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := findProjectRoot("/"); err == nil {
		t.Fatal("accepted filesystem root")
	}
	marker(home)
	for _, cwd := range []utils.AbsPath{home, child} {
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
	if err := os.Remove(child.Join(".git").String()); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing-target", child.Join(".git").String()); err != nil {
		t.Fatal(err)
	}
	if _, err := findProjectRoot(child); err == nil {
		t.Fatal("accepted dangling symlink or skipped invalid marker")
	}
}

func TestFindProjectRootWithGitFile(t *testing.T) {
	home := testTempDir(t)
	project := home.Join("project")
	child := project.Join("nested")
	if _, err := child.MkdirAll(0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(project.Join(".git").String(), []byte("gitdir: /other/repo/.git/worktrees/project\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if root, err := findProjectRoot(child); err != nil || root != project {
		t.Fatalf("Git file root: %q, %v", root, err)
	}
}

func TestRejectGitMarkerSymlinkToDirectory(t *testing.T) {
	home := testTempDir(t)
	project := home.Join("project")
	if err := os.Mkdir(project.String(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(home.String(), project.Join(".git").String()); err != nil {
		t.Fatal(err)
	}
	if _, err := findProjectRoot(project); err == nil {
		t.Fatal("accepted symlink to directory")
	}
}

func TestPathOverlapUsesPathBoundaries(t *testing.T) {
	for _, test := range []struct {
		first, second utils.AbsPath
		want          bool
	}{
		{"/work", "/work", true}, {"/work/sub", "/work", true},
		{"/", "/work", true}, {"/work/./sub/", "/work", true},
		{"/work-other", "/work", false}, {"/work/../outside", "/work", false}, {"", "/", false},
	} {
		if forward, reverse := test.first.Overlap(test.second), test.second.Overlap(test.first); forward != test.want || reverse != test.want {
			t.Errorf("overlap for %q and %q = (%t, %t), want %t in both directions", test.first, test.second, forward, reverse, test.want)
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
