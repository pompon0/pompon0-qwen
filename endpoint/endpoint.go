// Package endpoint handles model API protocols independently of the harness.
package endpoint

import (
	"errors"
	"net/url"
	"strings"
)

type Protocol string

const (
	OpenAIChatCompletions Protocol = "openai-chat-completions"
	OpenAIResponses       Protocol = "openai-responses"
	AnthropicMessages     Protocol = "anthropic-messages"
)

// Config describes the API connection used to configure a harness.
type Config struct {
	Protocol Protocol
	BaseURL  url.URL
}

// APIKey is the configured credential. An empty value supplies no credential.
type APIKey string

func (key APIKey) Verify() error {
	if strings.ContainsAny(string(key), "\x00\r\n") {
		return errors.New("apiKey must not contain NUL bytes or line breaks")
	}
	return nil
}
