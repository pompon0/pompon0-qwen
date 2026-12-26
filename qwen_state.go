package main

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/pompon0/pompon0-qwen/utils"
)

// qwenFlags sets the model, endpoint, and API key for the Qwen invocation.
func (s sandboxSettings) qwenFlags() ([]string, error) {
	baseURL := s.Endpoint.Or("")
	model := s.Model.Or("")
	key := s.APIKey.Or("")
	if baseURL == "" && key != "" {
		return nil, errors.New("apiKey requires an endpoint")
	}
	if model == "" && baseURL == "" {
		return nil, nil
	}
	if strings.TrimSpace(model) == "" || strings.ContainsRune(model, 0) {
		return nil, errors.New("model must be set to a nonempty model ID")
	}
	flags := []string{"--model=" + model}
	if baseURL == "" {
		return flags, nil
	}
	endpoint, err := url.Parse(baseURL)
	if err != nil || (endpoint.Scheme != "https" && endpoint.Scheme != "http") || endpoint.Hostname() == "" ||
		endpoint.User != nil || endpoint.RawQuery != "" || endpoint.ForceQuery || endpoint.Fragment != "" {
		return nil, errors.New("endpoint must be an HTTP(S) base URL without credentials, query, or fragment")
	}
	if key == "" {
		key = "missing"
	}
	if strings.TrimSpace(key) == "" || strings.ContainsAny(key, "\x00\r\n") {
		return nil, errors.New("apiKey must be nonempty and contain no NUL bytes or line breaks")
	}
	return append(flags, "--auth-type", "openai", "--openai-base-url", endpoint.String(), "--openai-api-key="+key), nil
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
