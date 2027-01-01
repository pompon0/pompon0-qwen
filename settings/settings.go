// Package settings parses the launcher configuration for named sandboxes.
package settings

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/pompon0/pompon0-qwen/endpoint"
	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/tcp"
	"github.com/pompon0/pompon0-qwen/utils/yaml"
)

// Name identifies a configured sandbox.
type Name string

// DefaultPath is the configuration path relative to the user's home.
const DefaultPath = "~/.config/code-box/settings.yaml"

var namePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)

// ParseName validates a sandbox name from the command line or configuration.
func ParseName(value string) (Name, error) {
	if !namePattern.MatchString(value) {
		return "", fmt.Errorf("invalid sandbox name %q: use letters, digits, dots, underscores or hyphens, starting with a letter or digit", value)
	}
	return Name(value), nil
}

// Config contains the configured sandboxes by name.
type Config map[Name]*Sandbox

// Harness identifies the CLI run in a sandbox.
type Harness string

const (
	QwenCode   Harness = "qwen-code"
	ClaudeCode Harness = "claude-code"
	Codex      Harness = "codex"
)

var harnessProtocols = map[Harness][]endpoint.Protocol{
	QwenCode:   {endpoint.OpenAIChatCompletions, endpoint.OpenAIResponses, endpoint.AnthropicMessages},
	ClaudeCode: {endpoint.AnthropicMessages},
	Codex:      {endpoint.OpenAIResponses},
}

func (h Harness) Verify() error {
	if _, ok := harnessProtocols[h]; !ok {
		return fmt.Errorf("unknown harness %q: expected qwen-code, claude-code, or codex", h)
	}
	return nil
}

// Sandbox holds the resolved configuration for one sandbox.
type Sandbox struct {
	Harness  Harness
	Home     utils.AbsPath
	Network  Network
	Protocol endpoint.Protocol
	URL      string
	Model    utils.Option[string]
	APIKey   utils.Option[string]
}

type configYAML struct {
	Sandboxes []sandboxYAML `yaml:"sandboxes"`
}

type sandboxYAML struct {
	Name     string                `yaml:"name"`
	Harness  yaml.Option[string]   `yaml:"harness"`
	Protocol endpoint.Protocol     `yaml:"protocol"`
	URL      string                `yaml:"url"`
	Home     yaml.Option[string]   `yaml:"home"`
	Network  yaml.Option[[]string] `yaml:"network"`
	Model    yaml.Option[string]   `yaml:"model"`
	APIKey   yaml.Option[string]   `yaml:"apiKey"`
}

// Parse converts the YAML entries into resolved sandbox configuration.
func Parse(rawYAML []byte) (Config, error) {
	raw, err := yaml.Unmarshal[configYAML](rawYAML)
	if err != nil {
		return nil, fmt.Errorf("yaml.Unmarshal(settings): %w", err)
	}
	config := make(Config, len(raw.Sandboxes))
	for _, entry := range raw.Sandboxes {
		name, err := ParseName(entry.Name)
		if err != nil {
			return nil, err
		}
		if _, exists := config[name]; exists {
			return nil, fmt.Errorf("duplicate sandbox name %q", name)
		}
		sandbox, err := entry.convert(name)
		if err != nil {
			return nil, fmt.Errorf("sandbox %q: %w", name, err)
		}
		config[name] = sandbox
	}
	return config, nil
}

// DefaultHome returns the home-relative path for a sandbox.
func DefaultHome(name Name) string {
	return "~/.cache/code-box/" + string(name)
}

func (s sandboxYAML) convert(name Name) (*Sandbox, error) {
	harness := Harness(s.Harness.ToOption().Or(string(QwenCode)))
	if err := harness.Verify(); err != nil {
		return nil, err
	}
	network, err := parseNetwork(s.Network.ToOption().Or(nil))
	if err != nil {
		return nil, fmt.Errorf("parseNetwork(): %w", err)
	}
	resolvedHome, err := utils.ResolveAbsPath(s.Home.ToOption().Or(DefaultHome(name)))
	if err != nil {
		return nil, fmt.Errorf("ResolveAbsPath(sandbox home): %w", err)
	}
	sandbox := &Sandbox{
		Harness:  harness,
		Home:     resolvedHome,
		Network:  network,
		Protocol: s.Protocol,
		URL:      s.URL,
		Model:    s.Model.ToOption(),
		APIKey:   s.APIKey.ToOption(),
	}
	if _, err := sandbox.InferenceConfig(); err != nil {
		return nil, err
	}
	return sandbox, nil
}

// InferenceConfig selects and validates the inference API for this sandbox.
func (s *Sandbox) InferenceConfig() (endpoint.Config, error) {
	cfg := endpoint.Config{Protocol: s.Protocol}
	var err error
	switch s.Protocol {
	case endpoint.OpenAIChatCompletions, endpoint.OpenAIResponses:
		cfg.BaseURL, err = endpoint.ParseOpenAIBaseURL(s.URL)
	case endpoint.AnthropicMessages:
		cfg.BaseURL, err = endpoint.ParseAnthropicBaseURL(s.URL)
	default:
		return endpoint.Config{}, fmt.Errorf("unknown protocol %q: expected openai-chat-completions, openai-responses, or anthropic-messages", s.Protocol)
	}
	if err := s.Harness.Verify(); err != nil {
		return endpoint.Config{}, err
	}
	if !slices.Contains(harnessProtocols[s.Harness], s.Protocol) {
		return endpoint.Config{}, fmt.Errorf("harness %q does not support protocol %q", s.Harness, s.Protocol)
	}
	if err != nil {
		return endpoint.Config{}, err
	}
	return cfg, nil
}

// Network holds the allowed address classes and explicit endpoints.
type Network struct {
	AllowedPublic  bool
	AllowedPrivate bool
	Endpoints      []tcp.HostPort
}

// parseNetwork parses one destination per list entry.
func parseNetwork(entries []string) (Network, error) {
	var network Network
	for _, entry := range entries {
		entry = strings.TrimSpace(entry)
		switch entry {
		case "public":
			network.AllowedPublic = true
		case "private":
			network.AllowedPrivate = true
		case "all":
			network.AllowedPublic, network.AllowedPrivate = true, true
		default:
			endpoint, err := tcp.ParseHostPort(entry)
			if err != nil {
				return Network{}, fmt.Errorf("ParseHostPort(%q): %w", entry, err)
			}
			network.Endpoints = append(network.Endpoints, endpoint)
		}
	}
	return network, nil
}
