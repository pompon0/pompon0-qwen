package sandbox

import (
	"os"
	"strings"
	"testing"

	"github.com/pompon0/pompon0-qwen/crun"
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

func TestSandboxMounts(t *testing.T) {
	target := testTempDir(t).Join("extra")
	extra := crun.Mount{Host: utils.Some(testTempDir(t))}
	config := &Config{
		ExtraMounts: map[utils.AbsPath]crun.Mount{target: extra},
	}
	static := map[utils.AbsPath]crun.Mount{"/usr": {Host: utils.Some[utils.AbsPath]("/usr")}}
	mounts, err := config.mounts(static)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := mounts[target]; !ok || got.Host != extra.Host || got.Writable != extra.Writable || got.File.IsPresent() || got.Symlink.IsPresent() {
		t.Fatalf("extra mount at %q = %+v, want %+v", target, got, extra)
	}
	config.ExtraMounts["/usr/"] = extra
	if _, err := config.mounts(static); err == nil || !strings.Contains(err.Error(), `duplicate mount destination "/usr"`) {
		t.Fatalf("mounts() = %v, want a collision at /usr", err)
	}
}

func TestEnvironmentAllowlist(t *testing.T) {
	config := &Config{Home: "/container/home", Username: "sandbox-user"}
	const unrelated = "CODE_BOX_TEST_UNRELATED"
	for name, value := range map[string]string{
		"HOME":    "/different-home",
		"PATH":    "/untrusted",
		"USER":    "untrusted",
		"LOGNAME": "untrusted",
		unrelated: "host value",
	} {
		t.Setenv(name, value)
	}
	t.Setenv("TERM", "")
	if err := os.Unsetenv("TERM"); err != nil {
		t.Fatal(err)
	}
	env := config.Environment()
	if env["HOME"] != config.Home.String() || env["PATH"] != "/usr/bin" || env["TERM"] != "xterm-256color" {
		t.Fatal("sandbox paths or defaults were not applied")
	}
	if env["USER"] != string(config.Username) || env["LOGNAME"] != string(config.Username) {
		t.Fatal("sandbox username was not applied")
	}
	if _, ok := env[unrelated]; ok {
		t.Errorf("unexpected environment key %s", unrelated)
	}
}
