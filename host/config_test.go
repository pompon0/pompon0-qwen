package host

import (
	"os"
	"strings"
	"testing"

	"github.com/pompon0/pompon0-qwen/tools"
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

func TestDiscoverProject(t *testing.T) {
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
	if _, err := discoverProject("/"); err == nil {
		t.Fatal("accepted filesystem root")
	}
	marker(home)
	for _, cwd := range []utils.AbsPath{home, child} {
		if root, err := discoverProject(cwd); err != nil || root != home {
			t.Fatalf("home Git marker from %q: got %q, %v", cwd, root, err)
		}
	}
	marker(project)
	if root, err := discoverProject(child); err != nil || root != project {
		t.Fatalf("got %q, %v", root, err)
	}
	marker(child)
	if root, err := discoverProject(child); err != nil || root != child {
		t.Fatalf("nearest marker: %q, %v", root, err)
	}
	if err := os.Remove(child.Join(".git").String()); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing-target", child.Join(".git").String()); err != nil {
		t.Fatal(err)
	}
	if _, err := discoverProject(child); err == nil {
		t.Fatal("accepted dangling symlink or skipped invalid marker")
	}
}

func TestDiscoverProjectWithGitFile(t *testing.T) {
	home := testTempDir(t)
	project := home.Join("project")
	child := project.Join("nested")
	if _, err := child.MkdirAll(0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(project.Join(".git").String(), []byte("gitdir: /other/repo/.git/worktrees/project\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if root, err := discoverProject(child); err != nil || root != project {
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
	if _, err := discoverProject(project); err == nil {
		t.Fatal("accepted symlink to directory")
	}
}

func TestDiscoverConfigRejectsInvalidHostLayout(t *testing.T) {
	root := testTempDir(t)
	home := root.Join("home")
	outside := root.Join("home-other/project")
	for _, project := range []utils.AbsPath{home, outside} {
		if _, err := project.Join(".git").MkdirAll(0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, wd := range []utils.AbsPath{home, outside} {
		t.Run(wd.String(), func(t *testing.T) {
			t.Setenv("HOME", home.String())
			t.Chdir(wd.String())
			if _, err := DiscoverConfig(t.Context()); err == nil || !strings.Contains(err.Error(), "must be strictly inside host home") {
				t.Fatalf("DiscoverConfig() error = %v, want invalid project location", err)
			}
		})
	}
}

func TestDiscoverConfigResolvesPaths(t *testing.T) {
	if _, err := tools.Discover(t.Context()); err != nil {
		t.Skipf("host tools unavailable: %v", err)
	}
	root := testTempDir(t)
	home := root.Join("home")
	project := home.Join("project")
	git := project.Join(".git")
	if _, err := git.MkdirAll(0o700); err != nil {
		t.Fatal(err)
	}
	homeLink := root.Join("home-link")
	if err := os.Symlink(home.String(), homeLink.String()); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", homeLink.String())
	t.Chdir(homeLink.Join("project").String())
	config, err := DiscoverConfig(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if config.Home() != home || config.Project() != project || config.WD() != project || config.ProjectGit() != git {
		t.Fatalf("discovered home=%q, project=%q, wd=%q, git=%q", config.Home(), config.Project(), config.WD(), config.ProjectGit())
	}
	executables := config.Tools()
	for _, path := range []utils.AbsPath{executables.Crun, executables.Pasta, executables.Node, executables.NPM} {
		if resolved, err := utils.ResolveAbsPath(path.String()); err != nil || resolved != path {
			t.Errorf("executable path %q resolves to %q, err=%v", path, resolved, err)
		}
	}
}
