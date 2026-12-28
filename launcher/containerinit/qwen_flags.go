package containerinit

import (
	"errors"
	"strings"

	"github.com/pompon0/pompon0-qwen/launcher/containerinit/config"
	"github.com/pompon0/pompon0-qwen/settings"
)

// qwenFlags sets the model, endpoint, and API key for the Qwen invocation.
func qwenFlags(s *settings.Sandbox, model string) ([]string, error) {
	if strings.TrimSpace(model) == "" || strings.ContainsRune(model, 0) {
		return nil, errors.New("model must be set to a nonempty model ID")
	}
	key := config.EffectiveAPIKey(s.APIKey)
	if err := key.Verify(); err != nil {
		return nil, err
	}
	return []string{
		"--model=" + model,
		"--approval-mode=yolo",
		"--sandbox=false",
		"--auth-type", "openai",
		"--openai-base-url", s.Endpoint,
		"--openai-api-key=" + string(key),
	}, nil
}
