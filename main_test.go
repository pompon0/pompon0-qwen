package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/pompon0/pompon0-qwen/firewall"
	"github.com/pompon0/pompon0-qwen/settings"
	"github.com/pompon0/pompon0-qwen/tools"
	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/tcp"
	"golang.org/x/sys/unix"
)

func TestInheritedTerminalIsCloseOnExec(t *testing.T) {
	const child = "QWEN_TEST_INHERITED_TERMINAL"
	if os.Getenv(child) == "1" {
		if _, err := unix.IoctlGetTermios(3, unix.TCGETS); err != nil {
			t.Fatalf("expected a terminal on inherited fd 3: %v", err)
		}
		if err := markInheritedFilesCloseOnExec(); err != nil {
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
	if code, ok := exitCode(err); !ok || code != 23 {
		t.Fatalf("exitCode(%v) = %d, %t, want 23, true", err, code, ok)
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
	for _, args := range [][]string{nil, {""}, {"--dryrun"}, {"--health-check", "work"}, {"work", "extra"}, {"health-check", "work", "extra"}, {"../work"}, {"a/b"}, {internalFlag}, {"qwen", "help"}} {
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
	if strings.Contains(output.String(), internalFlag) {
		t.Fatal("private protocol flags exposed in help")
	}
	for _, name := range []string{"qwen-box", "--dryrun", "--help", "--qwen-version", "settings.yaml"} {
		if !strings.Contains(output.String(), name) {
			t.Errorf("help is missing %s", name)
		}
	}
	for _, removed := range []string{"--health-check", "--model", "--auth-type", "--openai-base-url", "--net"} {
		if strings.Contains(output.String(), removed) {
			t.Errorf("help advertises removed launcher flag %s", removed)
		}
	}
	for _, misleading := range []string{"help for qwen-box", "[command] --help"} {
		if strings.Contains(output.String(), misleading) {
			t.Errorf("misleading launcher help: %s", output.String())
		}
	}
	if !strings.Contains(output.String(), "Usage:\n  qwen-box [options] SANDBOX\n\nOptions:") {
		t.Errorf("unexpected launcher usage: %s", output.String())
	}
}

func TestQwenVersionSelection(t *testing.T) {
	for _, test := range []struct {
		arguments []string
		version   tools.NPMVersion
		dryRun    bool
	}{
		{arguments: []string{"work"}, version: "latest"},
		{arguments: []string{"--qwen-version", "0.26.1", "work"}, version: "0.26.1"},
		{arguments: []string{"--qwen-version=nightly", "work"}, version: "nightly"},
		{arguments: []string{"--qwen-version", "0.26.1", "--dryrun", "work"}, version: "0.26.1", dryRun: true},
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

func TestRejectInvalidQwenVersions(t *testing.T) {
	for _, arguments := range [][]string{
		{"--qwen-version"}, {"--qwen-version="},
		{"--qwen-version=file:/tmp/package", "qwen"},
		{"--qwen-version=npm:other-package", "qwen"},
		{"--qwen-version=../package", "qwen"},
	} {
		if _, err := parseArgs(arguments); err == nil {
			t.Errorf("accepted invalid version arguments %v", arguments)
		}
	}
}

func TestQwenSessionConfigRejectsInvalidPaths(t *testing.T) {
	for _, request := range []qwenSessionConfig{
		{Canary: "relative-canary", EntryPoint: "bin/qwen"},
		{Canary: "/host/canary", EntryPoint: "/absolute/qwen"},
		{Canary: "/host/canary", EntryPoint: "../outside/qwen"},
	} {
		if err := request.Verify(); err == nil {
			t.Errorf("Verify(%+v) accepted an invalid path", request)
		}
	}
}

func TestQwenSessionConfigRequiresSelectedSandbox(t *testing.T) {
	session := qwenSessionConfig{Canary: "/tmp/host-canary", EntryPoint: "bin/qwen"}
	if err := session.Verify(); err == nil || !strings.Contains(err.Error(), "requires a selected sandbox") {
		t.Fatalf("Verify() = %v, want missing sandbox error", err)
	}
}

func TestCmdInternalVerify(t *testing.T) {
	launcher := utils.Some(cmdLauncher{})
	session := qwenSessionConfig{
		Canary: "/tmp/host-canary", EntryPoint: "bin/qwen",
		Selected: &settings.Sandbox{Endpoint: "http://model.test/v1"}, LaunchDevpts: 123,
	}
	for _, test := range []struct {
		name    string
		request cmdInternal
		valid   bool
	}{
		{"launcher", cmdInternal{Launcher: launcher}, true},
		{"workload with preflight", cmdInternal{Container: utils.Some(cmdContainer{Session: session})}, true},
		{"dry run with preflight", cmdInternal{Container: utils.Some(cmdContainer{Session: session, DryRun: true})}, true},
		{"no payload", cmdInternal{}, false},
		{"both payloads", cmdInternal{Launcher: launcher, Container: utils.Some(cmdContainer{Session: session})}, false},
		{"missing session config", cmdInternal{Container: utils.Some(cmdContainer{})}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := test.request.Verify(); (err == nil) != test.valid {
				t.Fatalf("Verify() = %v, want valid=%t", err, test.valid)
			}
		})
	}
}

func TestContainerConfigurationRoundTrip(t *testing.T) {
	want := cmdInternal{Container: utils.Some(cmdContainer{
		DryRun: true,
		Session: qwenSessionConfig{
			Canary: "/tmp/host-canary", EntryPoint: "bin/qwen",
			LaunchDevpts: 123,
			Selected: &settings.Sandbox{
				Home: "/home/sandbox", Endpoint: "https://model.test/v1",
				Model: utils.Some("model-a"), APIKey: utils.Some("test-key"),
				Network: settings.Network{AllowedPrivate: true, Endpoints: []tcp.HostPort{{Hostname: "model.test", Port: 443}}},
			},
			Policy: firewall.Firewall{AllowedPrivate: true, Allowed: []netip.AddrPort{netip.MustParseAddrPort("192.0.2.1:443")}},
		},
	})}
	input, err := openInternalRequest(want)
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	var got cmdInternal
	decoder := json.NewDecoder(input)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatal("container request changed after encoding and decoding")
	}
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
		cmd, input, err := sandboxSupervisor(t.Context(), test.args)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = input.Close() })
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
