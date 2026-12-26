package main

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/pompon0/pompon0-qwen/settings"
	"github.com/pompon0/pompon0-qwen/utils"
)

// qwenFlags sets the model, endpoint, and API key for the Qwen invocation.
func qwenFlags(s *settings.Sandbox) ([]string, error) {
	key := s.APIKey.Or("")
	if key == "" {
		key = "missing"
	}
	if strings.TrimSpace(key) == "" || strings.ContainsAny(key, "\x00\r\n") {
		return nil, errors.New("apiKey must be nonempty and contain no NUL bytes or line breaks")
	}
	var flags []string
	if model, ok := s.Model.Get(); ok {
		if strings.TrimSpace(model) == "" || strings.ContainsRune(model, 0) {
			return nil, errors.New("model must be set to a nonempty model ID")
		}
		flags = append(flags, "--model="+model)
	}
	return append(flags, "--auth-type", "openai", "--openai-base-url", s.Endpoint, "--openai-api-key="+key), nil
}

// prepareQwenState creates Qwen's writable state directory in the sandbox home.
func prepareQwenState(home utils.AbsPath) error {
	sandbox, err := home.OpenRoot()
	if err != nil {
		return fmt.Errorf("OpenRoot(sandbox home): %w", err)
	}
	defer sandbox.Close()
	if err := sandbox.Mkdir(".qwen", 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("Mkdir(sandbox .qwen): %w", err)
	}
	state, err := sandbox.Lstat(".qwen")
	if err != nil {
		return fmt.Errorf("Lstat(sandbox .qwen): %w", err)
	}
	if !state.IsDir() {
		return fmt.Errorf("sandbox .qwen must be a directory")
	}
	return nil
}
