package launcher

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/pompon0/pompon0-qwen/internal/process"
	"github.com/pompon0/pompon0-qwen/settings"
	"github.com/pompon0/pompon0-qwen/tools"
	"golang.org/x/sys/unix"
)

func TestInheritedTerminalIsCloseOnExec(t *testing.T) {
	const child = "QWEN_TEST_INHERITED_TERMINAL"
	if os.Getenv(child) == "1" {
		if _, err := unix.IoctlGetTermios(3, unix.TCGETS); err != nil {
			t.Fatalf("expected a terminal on inherited fd 3: %v", err)
		}
		if err := process.MarkInheritedFilesCloseOnExec(); err != nil {
			t.Fatal(err)
		}
		if err := exec.CommandContext(t.Context(), "/bin/bash", "-ec", `[[ ! -e /proc/$$/fd/3 ]]`).Run(); err != nil {
			t.Fatalf("child inherited the terminal: %v", err)
		}
		return
	}
	terminal, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer terminal.Close()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), executable, "-test.run=^TestInheritedTerminalIsCloseOnExec$")
	cmd.Env = append(cmd.Environ(), child+"=1")
	cmd.ExtraFiles = []*os.File{terminal}
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("check inherited terminal: %v\n%s", err, output)
	}
}

func TestExitCodeExtractsWrappedProcessStatus(t *testing.T) {
	processErr := exec.CommandContext(t.Context(), "/bin/sh", "-c", "exit 23").Run()
	err := errors.Join(processErr, errors.New("cleanup failed"))
	if code, ok := process.ExitCode(err); !ok || code != 23 {
		t.Fatalf("process.ExitCode(%v) = %d, %t, want 23, true", err, code, ok)
	}
}

func TestLauncherParsing(t *testing.T) {
	for _, test := range []struct {
		args    []string
		sandbox settings.Name
		help    bool
		dryRun  bool
	}{
		{args: []string{"work"}, sandbox: "work"},
		{args: []string{"qwen"}, sandbox: "qwen"},
		{args: []string{"help"}, sandbox: "help"},
		{args: []string{"health-check"}, sandbox: "health-check"},
		{args: []string{"internal"}, sandbox: "internal"},
		{args: []string{"--help"}, help: true},
		{args: []string{"-h"}, help: true},
		{args: []string{"--dryrun", "--help"}, help: true, dryRun: true},
		{args: []string{"--dryrun", "work"}, sandbox: "work", dryRun: true},
		{args: []string{"health-check", "--dryrun"}, sandbox: "health-check", dryRun: true},
	} {
		original := slices.Clone(test.args)
		got, err := parseArgs(test.args)
		if err != nil || got.Help != test.help || got.DryRun != test.dryRun || got.Sandbox != test.sandbox {
			t.Errorf("parse %v: got %v, %v", test.args, got, err)
		}
		if !slices.Equal(original, test.args) {
			t.Fatal("parser modified its input")
		}
	}
}

func TestRejectInvalidLauncherArguments(t *testing.T) {
	for _, args := range [][]string{nil, {""}, {"--dryrun"}, {"--health-check", "work"}, {"work", "extra"}, {"health-check", "work", "extra"}, {"../work"}, {"a/b"}, {"--internal"}, {"qwen", "help"}} {
		if _, err := parseArgs(args); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
}

func TestLauncherRejectsEndpointFlags(t *testing.T) {
	for _, mode := range [][]string{{"work"}, {"--dryrun", "work"}} {
		for _, flag := range []string{"--net=public", "--model=local", "-mlocal", "--auth-type=openai", "--openai-base-url=http://192.168.1.50:11434/v1"} {
			arguments := append(slices.Clone(mode), flag)
			if _, err := parseArgs(arguments); err == nil {
				t.Errorf("accepted removed endpoint flag: %v", arguments)
			}
		}
	}
	for _, arguments := range [][]string{
		{"--model"}, {"--auth-type"}, {"--openai-base-url"},
		{"--unknown-qwen-flag=value"}, {"--prompt", "hello"},
		{"work", "prompt"}, {"--dryrun", "work", "--", "--model=other"},
		{"work", "--", "--model=other"}, {"work", "--", "--help"}, {"work", "--", "prompt"},
	} {
		if _, err := parseArgs(arguments); err == nil {
			t.Errorf("accepted invalid launcher arguments %v", arguments)
		}
	}
}

func TestLauncherHelp(t *testing.T) {
	var output bytes.Buffer
	args, err := parseArgs([]string{"--help"})
	if err != nil || !args.Help {
		t.Fatalf("help dispatch: %+v, %v", args, err)
	}
	if err := printHelp(&output, args.DryRun); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(output.String(), "--internal") {
		t.Fatal("private protocol flags exposed in help")
	}
	for _, name := range []string{"code-box", "--dryrun", "--help", "--harness-version", "settings.yaml"} {
		if !strings.Contains(output.String(), name) {
			t.Errorf("help is missing %s", name)
		}
	}
	for _, removed := range []string{"--health-check", "--model", "--auth-type", "--openai-base-url", "--net"} {
		if strings.Contains(output.String(), removed) {
			t.Errorf("help advertises removed launcher flag %s", removed)
		}
	}
	for _, misleading := range []string{"help for code-box", "[command] --help"} {
		if strings.Contains(output.String(), misleading) {
			t.Errorf("misleading launcher help: %s", output.String())
		}
	}
	if !strings.Contains(output.String(), "Usage:\n  code-box [options] SANDBOX\n\nOptions:") {
		t.Errorf("unexpected launcher usage: %s", output.String())
	}
}

func TestHarnessVersionSelection(t *testing.T) {
	for _, test := range []struct {
		arguments []string
		version   tools.NPMVersion
		dryRun    bool
	}{
		{arguments: []string{"work"}, version: "latest"},
		{arguments: []string{"--harness-version", "0.26.1", "work"}, version: "0.26.1"},
		{arguments: []string{"--harness-version=nightly", "work"}, version: "nightly"},
		{arguments: []string{"--harness-version", "0.26.1", "--dryrun", "work"}, version: "0.26.1", dryRun: true},
	} {
		args, err := parseArgs(test.arguments)
		if err != nil {
			t.Fatalf("arguments %v: %v", test.arguments, err)
		}
		if args.Version != test.version || args.DryRun != test.dryRun {
			t.Errorf("arguments %v: got %+v", test.arguments, args)
		}
	}
}

func TestRejectInvalidHarnessVersions(t *testing.T) {
	for _, arguments := range [][]string{
		{"--harness-version"}, {"--harness-version="},
		{"--harness-version=file:/tmp/package", "qwen"},
		{"--harness-version=npm:other-package", "qwen"},
		{"--harness-version=../package", "qwen"},
	} {
		if _, err := parseArgs(arguments); err == nil {
			t.Errorf("accepted invalid version arguments %v", arguments)
		}
	}
}
