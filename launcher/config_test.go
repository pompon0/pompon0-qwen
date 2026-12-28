package launcher

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/pompon0/pompon0-qwen/host"
	"github.com/pompon0/pompon0-qwen/tools"
	"github.com/pompon0/pompon0-qwen/utils"
	"golang.org/x/sys/unix"
)

func testTempDir(t *testing.T) utils.AbsPath {
	t.Helper()
	path, err := utils.ResolveAbsPath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func TestWorkspaceMountsRejectsHomeSymlinkIntoProject(t *testing.T) {
	if _, err := tools.Discover(t.Context()); err != nil {
		t.Skipf("host tools unavailable: %v", err)
	}
	home := testTempDir(t)
	project := home.Join("project")
	if _, err := project.Join(".git").MkdirAll(0o700); err != nil {
		t.Fatal(err)
	}
	cache, err := home.Join(".cache").MkdirAll(0o700)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(project.String(), cache.Join("qwen-box").String()); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home.String())
	t.Chdir(project.String())
	config, err := host.DiscoverConfig(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	link := cache.Join("qwen-box")
	if _, err := workspaceMounts(config, link, nil); !errors.Is(err, unix.ELOOP) {
		t.Fatalf("workspaceMounts() through an unresolved symlink = %v, want ELOOP", err)
	}
	resolved, err := utils.ResolveAbsPath(link.String())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := workspaceMounts(config, resolved, nil); err == nil || !strings.Contains(err.Error(), "overlaps the project") {
		t.Fatalf("workspaceMounts() = %v, want sandbox home overlap", err)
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
