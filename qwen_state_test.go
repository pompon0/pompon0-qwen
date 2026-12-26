package main

import (
	"os"
	"slices"
	"testing"

	"github.com/pompon0/pompon0-qwen/settings"
	"github.com/pompon0/pompon0-qwen/utils"
)

func TestQwenFlags(t *testing.T) {
	const endpoint = "https://gateway.example/v1"
	for _, test := range []struct {
		sandbox settings.Sandbox
		want    []string
	}{
		{
			settings.Sandbox{Endpoint: endpoint + "?api-version=2026-01-01"},
			[]string{"--approval-mode=yolo", "--sandbox=false", "--auth-type", "openai", "--openai-base-url", endpoint + "?api-version=2026-01-01", "--openai-api-key=missing"},
		},
		{
			settings.Sandbox{Endpoint: endpoint, Model: utils.Some("example/model")},
			[]string{"--model=example/model", "--approval-mode=yolo", "--sandbox=false", "--auth-type", "openai", "--openai-base-url", endpoint, "--openai-api-key=missing"},
		},
		{
			settings.Sandbox{Endpoint: endpoint, Model: utils.Some("example/model"), APIKey: utils.Some("")},
			[]string{"--model=example/model", "--approval-mode=yolo", "--sandbox=false", "--auth-type", "openai", "--openai-base-url", endpoint, "--openai-api-key=missing"},
		},
		{
			settings.Sandbox{Endpoint: endpoint, Model: utils.Some("example/model"), APIKey: utils.Some("test-key")},
			[]string{"--model=example/model", "--approval-mode=yolo", "--sandbox=false", "--auth-type", "openai", "--openai-base-url", endpoint, "--openai-api-key=test-key"},
		},
	} {
		flags, err := qwenFlags(&test.sandbox)
		if err != nil || !slices.Equal(flags, test.want) {
			t.Errorf("qwenFlags(%+v) = %v, %v, want %v", test.sandbox, flags, err, test.want)
		}
	}
}

func TestQwenFlagsRejectInvalidSettings(t *testing.T) {
	const endpoint = "https://gateway.example/v1"
	for _, sandbox := range []settings.Sandbox{
		{Endpoint: endpoint, Model: utils.Some("")},
		{Endpoint: endpoint, APIKey: utils.Some("line\nbreak")},
	} {
		if _, err := qwenFlags(&sandbox); err == nil {
			t.Errorf("accepted invalid provider settings %+v", sandbox)
		}
	}
}

func TestPrepareQwenStateCreatesPrivateDirectory(t *testing.T) {
	sandbox := testTempDir(t)
	if err := prepareQwenState(sandbox); err != nil {
		t.Fatal(err)
	}
	directory := sandbox.Join(".qwen")
	if info, err := os.Stat(directory.String()); err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("Qwen state directory: %v, %v", info, err)
	}
	if err := prepareQwenState(sandbox); err != nil {
		t.Fatal(err)
	}
}

func TestPrepareQwenStateRejectsSymlinkDirectory(t *testing.T) {
	home := testTempDir(t)
	if err := os.Symlink(t.TempDir(), home.Join(".qwen").String()); err != nil {
		t.Fatal(err)
	}
	if err := prepareQwenState(home); err == nil {
		t.Fatal("accepted a symlink as the Qwen state directory")
	}
}
