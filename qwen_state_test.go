package main

import (
	"os"
	"slices"
	"testing"

	"github.com/pompon0/pompon0-qwen/utils"
)

func TestQwenFlags(t *testing.T) {
	for _, test := range []struct {
		settings sandboxSettings
		want     []string
	}{
		{sandboxSettings{}, nil},
		{sandboxSettings{Model: utils.Some("example/model")}, []string{"--model=example/model"}},
		{
			sandboxSettings{Endpoint: utils.Some("https://gateway.example/v1"), Model: utils.Some("example/model")},
			[]string{"--model=example/model", "--auth-type", "openai", "--openai-base-url", "https://gateway.example/v1", "--openai-api-key=missing"},
		},
		{
			sandboxSettings{Endpoint: utils.Some("https://gateway.example/v1"), Model: utils.Some("example/model"), APIKey: utils.Some("")},
			[]string{"--model=example/model", "--auth-type", "openai", "--openai-base-url", "https://gateway.example/v1", "--openai-api-key=missing"},
		},
		{
			sandboxSettings{Endpoint: utils.Some("https://gateway.example/v1"), Model: utils.Some("example/model"), APIKey: utils.Some("test-key")},
			[]string{"--model=example/model", "--auth-type", "openai", "--openai-base-url", "https://gateway.example/v1", "--openai-api-key=test-key"},
		},
	} {
		flags, err := test.settings.qwenFlags()
		if err != nil || !slices.Equal(flags, test.want) {
			t.Errorf("qwenFlags(%+v) = %v, %v, want %v", test.settings, flags, err, test.want)
		}
	}
}

func TestQwenFlagsRejectInvalidSettings(t *testing.T) {
	for _, settings := range []sandboxSettings{
		{Endpoint: utils.Some("https://gateway.example/v1")},
		{Endpoint: utils.Some("https://user:example@gateway.example/v1"), Model: utils.Some("example")},
		{Endpoint: utils.Some("gateway.example:8000"), Model: utils.Some("example")},
		{Endpoint: utils.Some("https://gateway.example/v1?key=example"), Model: utils.Some("example")},
		{APIKey: utils.Some("test-key")},
		{Endpoint: utils.Some("https://gateway.example/v1"), Model: utils.Some("example"), APIKey: utils.Some("line\nbreak")},
	} {
		if _, err := settings.qwenFlags(); err == nil {
			t.Errorf("accepted invalid provider settings %+v", settings)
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
