package main

import (
	"bytes"
	"errors"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/pompon0/pompon0-qwen/tools"
	"github.com/pompon0/pompon0-qwen/utils"
)

func TestExitCodeExtractsWrappedProcessStatus(t *testing.T) {
	processErr := exec.CommandContext(t.Context(), "/bin/sh", "-c", "exit 23").Run()
	err := errors.Join(processErr, errors.New("cleanup failed"))
	if code, ok := exitCode(err); !ok || code != 23 {
		t.Fatalf("exitCode(%v) = %d, %t, want 23, true", err, code, ok)
	}
}

func TestLauncherParsingPreservesForwardedArguments(t *testing.T) {
	for _, test := range []struct {
		args      []string
		mode      Mode
		forwarded []string
	}{
		{mode: ModeQwen},
		{args: []string{"qwen"}, mode: ModeQwen},
		{args: []string{"qwen", "--", "--model", "local"}, mode: ModeQwen, forwarded: []string{"--model", "local"}},
		{args: []string{"--", "--model=local", "--new-qwen-option", "value", "--", "health-check"}, mode: ModeQwen, forwarded: []string{"--model=local", "--new-qwen-option", "value", "--", "health-check"}},
		{args: []string{"--", "--prompt", "health-check"}, mode: ModeQwen, forwarded: []string{"--prompt", "health-check"}},
		{args: []string{"qwen", "--", "--", "--help", "health-check"}, mode: ModeQwen, forwarded: []string{"--", "--help", "health-check"}},
		{args: []string{"--", "--help"}, mode: ModeQwen, forwarded: []string{"--help"}},
		{args: []string{"--", "-h"}, mode: ModeQwen, forwarded: []string{"-h"}},
		{args: []string{"--", "health-check"}, mode: ModeQwen, forwarded: []string{"health-check"}},
		{args: []string{"--help"}, mode: ModeHelp},
		{args: []string{"-h"}, mode: ModeHelp},
		{args: []string{"health-check"}, mode: ModeHealthCheck},
	} {
		original := slices.Clone(test.args)
		got, err := parseArgs(test.args)
		if err != nil || got.Mode != test.mode || !slices.Equal(got.Arguments, test.forwarded) {
			t.Errorf("parse %v: got %v, %v", test.args, got, err)
		}
		if !slices.Equal(original, test.args) {
			t.Fatal("parser modified forwarded input")
		}
	}
}

func TestRejectInvalidLauncherModes(t *testing.T) {
	for _, args := range [][]string{{""}, {"shell"}, {"invalid"}, {"health-check", "extra"}, {internalCommand}} {
		if _, err := parseArgs(args); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
}

func TestLauncherRejectsEndpointFlags(t *testing.T) {
	for _, mode := range [][]string{{}, {"qwen"}, {"health-check"}} {
		for _, flag := range []string{"--model=local", "-mlocal", "--auth-type=openai", "--openai-base-url=http://192.168.1.50:11434/v1"} {
			arguments := append(slices.Clone(mode), flag)
			if _, err := parseArgs(arguments); err == nil {
				t.Errorf("accepted removed endpoint flag: %v", arguments)
			}
		}
	}
	forwarded := []string{"--model=other", "--auth-type=anthropic", "--openai-base-url=other", "--qwen-version=other"}
	got, err := parseArgs(append([]string{"--"}, forwarded...))
	if err != nil || !slices.Equal(got.Arguments, forwarded) || got.Version != "latest" {
		t.Fatalf("Qwen arguments affected launcher options: %+v, %v", got, err)
	}
	for _, arguments := range [][]string{
		{"--model"}, {"--auth-type"}, {"--openai-base-url"},
		{"--unknown-qwen-flag=value"}, {"--prompt", "hello"},
		{"qwen", "prompt"}, {"health-check", "--", "--model=other"},
	} {
		if _, err := parseArgs(arguments); err == nil {
			t.Errorf("accepted invalid launcher arguments %v", arguments)
		}
	}
}

func TestNetFlag(t *testing.T) {
	for _, test := range []struct {
		args []string
		want string
	}{
		{nil, ""},
		{[]string{"--net="}, ""},
		{[]string{"--", "--net=public"}, ""},
		{[]string{"--net=public"}, "public"},
		{[]string{"--net=private"}, "private"},
		{[]string{"--net=private,model.test:8000"}, "private,model.test:8000"},
		{[]string{"--net=public,private,model.test:8000"}, "all"},
		{[]string{"--net=private", "--net=public"}, "all"},
		{[]string{"qwen", "--net", "[FD12::50]:8000,192.168.1.50:11434"}, "192.168.1.50:11434,[fd12::50]:8000"},
		{[]string{"--net=Model.TEST:8000,192.168.1.50:11434"}, "192.168.1.50:11434,model.test:8000"},
		{[]string{"--net=public,192.168.1.50:11434", "health-check", "--net=[::ffff:192.168.1.50]:11434,model.test:8000"}, "public,192.168.1.50:11434,model.test:8000"},
		{[]string{"--net=192.168.1.50:11434", "--net="}, "192.168.1.50:11434"},
		{[]string{"--net=all", "--net=public,model.test:8000"}, "all"},
		{[]string{"--net=public,model.test:8000", "--net=all"}, "all"},
	} {
		got, err := parseArgs(test.args)
		if err != nil || got.Net.String() != test.want {
			t.Errorf("parseArgs(%v) gives network %q, %v, want %q", test.args, got.Net.String(), err, test.want)
		}
	}
	for _, value := range []string{
		"none", "PUBLIC", "all:80", "PUBLIC:80", "private:80", "192.168.1.50", "192.168.1.0/24",
		"http://192.168.1.50:8000", "192.168.1.50:0", "192.168.1.50:65536",
		"[fe80::1%eth0]:8000", "public,", ",", " ", ":8000", "model.test:http",
	} {
		if _, err := parseArgs([]string{"--net", value}); err == nil {
			t.Errorf("accepted invalid --net value %q", value)
		}
	}
	if _, err := parseArgs([]string{"--net"}); err == nil {
		t.Fatal("accepted --net without a value")
	}
}

func TestLauncherHelp(t *testing.T) {
	var output bytes.Buffer
	args, err := parseArgs([]string{"help"})
	if err != nil || args.Mode != ModeHelp {
		t.Fatalf("help dispatch: %+v, %v", args, err)
	}
	if err := printHelp(&output, args.Arguments); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(output.String(), internalCommand) {
		t.Fatal("private protocol flags exposed in help")
	}
	for _, name := range []string{"qwen", "health-check", "help", "--qwen-version", "--net"} {
		if !strings.Contains(output.String(), name) {
			t.Errorf("help is missing %s", name)
		}
	}
	for _, removed := range []string{"--model", "--auth-type", "--openai-base-url"} {
		if strings.Contains(output.String(), removed) {
			t.Errorf("help advertises removed launcher flag %s", removed)
		}
	}
	for _, misleading := range []string{"help for qwen-box", "[command] --help"} {
		if strings.Contains(output.String(), misleading) {
			t.Errorf("misleading launcher help: %s", output.String())
		}
	}
	for _, instruction := range []string{"qwen-box help", "forwarded to Qwen Code unchanged", "help [command]"} {
		if !strings.Contains(output.String(), instruction) {
			t.Errorf("help is missing %q: %s", instruction, output.String())
		}
	}
}

func TestQwenVersionSelection(t *testing.T) {
	for _, test := range []struct {
		arguments []string
		version   tools.NPMVersion
		mode      Mode
		forwarded []string
	}{
		{version: "latest", mode: ModeQwen},
		{arguments: []string{"--qwen-version", "0.26.1"}, version: "0.26.1", mode: ModeQwen},
		{arguments: []string{"--qwen-version=nightly", "--", "--model", "local"}, version: "nightly", mode: ModeQwen, forwarded: []string{"--model", "local"}},
		{arguments: []string{"--qwen-version", "0.26.1", "qwen", "--", "--prompt", "--qwen-version=other"}, version: "0.26.1", mode: ModeQwen, forwarded: []string{"--prompt", "--qwen-version=other"}},
		{arguments: []string{"--qwen-version", "0.26.1", "health-check"}, version: "0.26.1", mode: ModeHealthCheck},
	} {
		args, err := parseArgs(test.arguments)
		if err != nil {
			t.Fatalf("arguments %v: %v", test.arguments, err)
		}
		if args.Version != test.version || args.Mode != test.mode || !slices.Equal(args.Arguments, test.forwarded) {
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

func TestCmdHealthCheckRejectsInvalidPaths(t *testing.T) {
	for _, request := range []cmdHealthCheck{
		{Canary: "relative-canary", EntryPoint: "bin/qwen"},
		{Canary: "/host/canary", EntryPoint: "/absolute/qwen"},
		{Canary: "/host/canary", EntryPoint: "../outside/qwen"},
	} {
		if err := request.Verify(); err == nil {
			t.Errorf("Verify(%+v) accepted an invalid path", request)
		}
	}
}

func TestCmdInternalVerify(t *testing.T) {
	launcher := utils.Some(cmdLauncher{})
	workload := utils.Some([]commandArg{"/bin/true"})
	probe := utils.Some(cmdHealthCheck{Canary: "/tmp/host-canary", EntryPoint: "bin/qwen"})
	for _, test := range []struct {
		name    string
		request cmdInternal
		valid   bool
	}{
		{"launcher", cmdInternal{Launcher: launcher}, true},
		{"workload", cmdInternal{Container: utils.Some(cmdContainer{Workload: workload})}, true},
		{"health check", cmdInternal{Container: utils.Some(cmdContainer{HealthCheck: probe})}, true},
		{"no payload", cmdInternal{}, false},
		{"both payloads", cmdInternal{Launcher: launcher, Container: utils.Some(cmdContainer{Workload: workload})}, false},
		{"no action", cmdInternal{Container: utils.Some(cmdContainer{})}, false},
		{"both actions", cmdInternal{Container: utils.Some(cmdContainer{Workload: workload, HealthCheck: probe})}, false},
		{"empty workload", cmdInternal{Container: utils.Some(cmdContainer{Workload: utils.Some([]commandArg{})})}, false},
		{"invalid workload argument", cmdInternal{Container: utils.Some(cmdContainer{Workload: utils.Some([]commandArg{"/bin/true", "a\x00b"})})}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := test.request.Verify(); (err == nil) != test.valid {
				t.Fatalf("Verify() = %v, want valid=%t", err, test.valid)
			}
		})
	}
}

func TestSandboxSupervisorParsesArguments(t *testing.T) {
	for _, test := range []struct {
		args []string
		want string
		fail bool
	}{
		{args: []string{"help", "health-check"}, want: "Usage: qwen-box [options] health-check"},
		{args: []string{"--unknown-launcher-option"}, want: "unknown flag: --unknown-launcher-option", fail: true},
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
	}
}
