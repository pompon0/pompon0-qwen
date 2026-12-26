package main

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/pompon0/pompon0-qwen/settings"
	"github.com/pompon0/pompon0-qwen/utils"
)

type qwenAPIKey string

func effectiveQwenAPIKey(configured utils.Option[string]) qwenAPIKey {
	key := configured.Or("")
	if key == "" {
		key = "missing"
	}
	return qwenAPIKey(key)
}

func (key qwenAPIKey) Verify() error {
	if strings.TrimSpace(string(key)) == "" || strings.ContainsAny(string(key), "\x00\r\n") {
		return errors.New("apiKey must be nonempty and contain no NUL bytes or line breaks")
	}
	return nil
}

// qwenFlags sets the model, endpoint, and API key for the Qwen invocation.
func qwenFlags(s *settings.Sandbox) ([]string, error) {
	key := effectiveQwenAPIKey(s.APIKey)
	if err := key.Verify(); err != nil {
		return nil, err
	}
	var flags []string
	if model, ok := s.Model.Get(); ok {
		flag, err := qwenModelFlag(model)
		if err != nil {
			return nil, err
		}
		flags = append(flags, flag)
	}
	return append(flags,
		"--approval-mode=yolo",
		"--sandbox=false",
		"--auth-type", "openai",
		"--openai-base-url", s.Endpoint,
		"--openai-api-key="+string(key),
	), nil
}

func qwenModelFlag(model string) (string, error) {
	if strings.TrimSpace(model) == "" || strings.ContainsRune(model, 0) {
		return "", errors.New("model must be set to a nonempty model ID")
	}
	return "--model=" + model, nil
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
