package main

import (
	"bytes"
	"errors"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/pompon0/pompon0-qwen/settings"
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

func TestLauncherParsing(t *testing.T) {
	for _, test := range []struct {
		args        []string
		sandbox     settings.Name
		help        bool
		healthCheck bool
	}{
		{args: []string{"work"}, sandbox: "work"},
		{args: []string{"qwen"}, sandbox: "qwen"},
		{args: []string{"help"}, sandbox: "help"},
		{args: []string{"health-check"}, sandbox: "health-check"},
		{args: []string{"internal"}, sandbox: "internal"},
		{args: []string{"--help"}, help: true},
		{args: []string{"-h"}, help: true},
		{args: []string{"--health-check", "--help"}, help: true, healthCheck: true},
		{args: []string{"--health-check", "work"}, sandbox: "work", healthCheck: true},
		{args: []string{"health-check", "--health-check"}, sandbox: "health-check", healthCheck: true},
	} {
		original := slices.Clone(test.args)
		got, err := parseArgs(test.args)
		if err != nil || got.Help != test.help || got.HealthCheck != test.healthCheck || got.Sandbox != test.sandbox {
			t.Errorf("parse %v: got %v, %v", test.args, got, err)
		}
		if !slices.Equal(original, test.args) {
			t.Fatal("parser modified its input")
		}
	}
}

func TestRejectInvalidLauncherArguments(t *testing.T) {
	for _, args := range [][]string{nil, {""}, {"--health-check"}, {"work", "extra"}, {"health-check", "work", "extra"}, {"../work"}, {"a/b"}, {internalFlag}, {"qwen", "help"}} {
		if _, err := parseArgs(args); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
}

func TestLauncherRejectsEndpointFlags(t *testing.T) {
	for _, mode := range [][]string{{"work"}, {"--health-check", "work"}} {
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
		{"work", "prompt"}, {"--health-check", "work", "--", "--model=other"},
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
	if err := printHelp(&output, args.HealthCheck); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(output.String(), internalFlag) {
		t.Fatal("private protocol flags exposed in help")
	}
	for _, name := range []string{"qwen-box", "--health-check", "--help", "--qwen-version", "settings.yaml"} {
		if !strings.Contains(output.String(), name) {
			t.Errorf("help is missing %s", name)
		}
	}
	for _, removed := range []string{"--model", "--auth-type", "--openai-base-url", "--net"} {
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
		arguments   []string
		version     tools.NPMVersion
		healthCheck bool
	}{
		{arguments: []string{"work"}, version: "latest"},
		{arguments: []string{"--qwen-version", "0.26.1", "work"}, version: "0.26.1"},
		{arguments: []string{"--qwen-version=nightly", "work"}, version: "nightly"},
		{arguments: []string{"--qwen-version", "0.26.1", "--health-check", "work"}, version: "0.26.1", healthCheck: true},
	} {
		args, err := parseArgs(test.arguments)
		if err != nil {
			t.Fatalf("arguments %v: %v", test.arguments, err)
		}
		if args.Version != test.version || args.HealthCheck != test.healthCheck {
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
	probe := utils.Some(cmdHealthCheck{
		Canary: "/tmp/host-canary", EntryPoint: "bin/qwen", Endpoint: "http://model.test/v1", APIKey: "missing",
	})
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
		{args: []string{"--health-check", "--help"}, want: "Usage: qwen-box [options] --health-check SANDBOX"},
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
