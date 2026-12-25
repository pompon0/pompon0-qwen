package sandbox

import (
	"os"
	"strings"
	"testing"

	"github.com/pompon0/pompon0-qwen/host"
	"github.com/pompon0/pompon0-qwen/tools"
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

func TestSandboxMounts(t *testing.T) {
	home := testTempDir(t)
	project := home.Join("project")
	if _, err := project.Join(".git").MkdirAll(0o700); err != nil {
		t.Fatal(err)
	}
	target := project.Join("extra")
	extra := tools.Mount{Host: testTempDir(t)}
	config := &Config{
		Host:        testHostConfig(t, home, project),
		ExtraMounts: map[utils.AbsPath]tools.Mount{target: extra},
	}
	mounts, err := config.mounts()
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := mounts[target]; !ok || got != extra {
		t.Fatalf("extra mount at %q = %+v, want %+v", target, got, extra)
	}
	config.ExtraMounts["/usr/"] = extra
	if _, err := config.mounts(); err == nil || !strings.Contains(err.Error(), `duplicate mount destination "/usr"`) {
		t.Fatalf("mounts() = %v, want a collision at /usr", err)
	}
}

func TestSandboxMountsRejectsHomeSymlinkIntoProject(t *testing.T) {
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
	config := &Config{Host: testHostConfig(t, home, project)}
	if _, err := config.mounts(); err == nil || !strings.Contains(err.Error(), "overlaps the project") {
		t.Fatalf("mounts() = %v, want sandbox home overlap", err)
	}
}

func TestEnvironmentAllowlist(t *testing.T) {
	home := testTempDir(t)
	project := home.Join("project")
	if _, err := project.Join(".git").MkdirAll(0o700); err != nil {
		t.Fatal(err)
	}
	config := &Config{Host: testHostConfig(t, home, project)}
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
	env := config.Environment()
	if env["HOME"] != home.String() || env["PATH"] != "/usr/bin" || env["TERM"] != "xterm-256color" {
		t.Fatal("sandbox paths or defaults were not applied")
	}
	if _, ok := env[unrelated]; ok {
		t.Errorf("unexpected environment key %s", unrelated)
	}
}

func testHostConfig(t *testing.T, home, wd utils.AbsPath) *host.Config {
	t.Helper()
	if _, err := tools.Discover(); err != nil {
		t.Skipf("host tools unavailable: %v", err)
	}
	t.Setenv("HOME", home.String())
	t.Chdir(wd.String())
	config, err := host.DiscoverConfig()
	if err != nil {
		t.Fatal(err)
	}
	return config
}
