package start

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/pompon0/pompon0-qwen/internal/entrypoint"
)

const launcherFixtureEnv = "QWEN_TEST_START_LAUNCHER"

func TestMain(m *testing.M) {
	if status, handled := entrypoint.Run(context.Background()); handled {
		os.Exit(status)
	}
	os.Exit(m.Run())
}

func TestLauncherFixture(t *testing.T) {
	if os.Getenv(launcherFixtureEnv) != "1" {
		return
	}
	os.Exit(Run(os.Args[slices.Index(os.Args, "--")+1:]))
}

func TestSandboxSupervisorParsesArguments(t *testing.T) {
	for _, test := range []struct {
		args []string
		want string
		fail bool
	}{
		{args: []string{"--dryrun", "--help"}, want: "Usage: qwen-box [options] --dryrun SANDBOX"},
		{args: []string{"--unknown-launcher-option"}, want: "unknown flag: --unknown-launcher-option", fail: true},
		{args: []string{"--unknown-launcher-option\nadditional detail"}, want: "unknown flag: --unknown-launcher-option\nadditional detail", fail: true},
	} {
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), executable, append([]string{"-test.run=^TestLauncherFixture$", "--"}, test.args...)...)
		cmd.Env = append(cmd.Environ(), launcherFixtureEnv+"=1")
		output, err := cmd.CombinedOutput()
		if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
			t.Skipf("cannot create the setup namespaces: %v", err)
		}
		if (err != nil) != test.fail || !strings.Contains(string(output), test.want) {
			t.Errorf("sandbox arguments %q: %v, output %q, want %q", test.args, err, output, test.want)
		}
		if test.fail && !strings.HasPrefix(string(output), "origin=launcher ") {
			t.Errorf("launcher error log must begin with its origin: %s", output)
		}
	}
}
