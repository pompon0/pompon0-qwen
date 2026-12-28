package containerinit

import (
	"slices"
	"testing"

	"github.com/pompon0/pompon0-qwen/settings"
	"github.com/pompon0/pompon0-qwen/utils"
)

func TestQwenFlags(t *testing.T) {
	const endpoint = "https://gateway.example/v1"
	const model = "example/model"
	for _, test := range []struct {
		sandbox settings.Sandbox
		want    []string
	}{
		{
			settings.Sandbox{Endpoint: endpoint + "?api-version=2026-01-01"},
			[]string{"--model=" + model, "--approval-mode=yolo", "--sandbox=false", "--auth-type", "openai", "--openai-base-url", endpoint + "?api-version=2026-01-01", "--openai-api-key=missing"},
		},
		{
			settings.Sandbox{Endpoint: endpoint},
			[]string{"--model=" + model, "--approval-mode=yolo", "--sandbox=false", "--auth-type", "openai", "--openai-base-url", endpoint, "--openai-api-key=missing"},
		},
		{
			settings.Sandbox{Endpoint: endpoint, APIKey: utils.Some("")},
			[]string{"--model=" + model, "--approval-mode=yolo", "--sandbox=false", "--auth-type", "openai", "--openai-base-url", endpoint, "--openai-api-key=missing"},
		},
		{
			settings.Sandbox{Endpoint: endpoint, APIKey: utils.Some("test-key")},
			[]string{"--model=" + model, "--approval-mode=yolo", "--sandbox=false", "--auth-type", "openai", "--openai-base-url", endpoint, "--openai-api-key=test-key"},
		},
	} {
		flags, err := qwenFlags(&test.sandbox, model)
		if err != nil || !slices.Equal(flags, test.want) {
			t.Errorf("qwenFlags(%+v) = %v, %v, want %v", test.sandbox, flags, err, test.want)
		}
	}
}

func TestQwenFlagsRejectInvalidSettings(t *testing.T) {
	const endpoint = "https://gateway.example/v1"
	for _, test := range []struct {
		model  string
		apiKey utils.Option[string]
	}{
		{},
		{model: "example/model", apiKey: utils.Some("line\nbreak")},
	} {
		if _, err := qwenFlags(&settings.Sandbox{Endpoint: endpoint, APIKey: test.apiKey}, test.model); err == nil {
			t.Errorf("accepted invalid provider settings %+v", test)
		}
	}
}
