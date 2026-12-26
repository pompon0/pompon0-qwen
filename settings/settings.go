// Package settings parses the launcher configuration for named sandboxes.
package settings

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/tcp"
	"github.com/pompon0/pompon0-qwen/utils/yaml"
)

// Name identifies a configured sandbox.
type Name string

// DefaultPath is the configuration path relative to the user's home.
const DefaultPath = "~/.config/qwen-box/settings.yaml"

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

// Sandbox holds the resolved configuration for one sandbox.
type Sandbox struct {
	Home     utils.AbsPath
	Network  Network
	Endpoint string
	Model    utils.Option[string]
	APIKey   utils.Option[string]
}

type configYAML struct {
	Sandboxes []sandboxYAML `yaml:"sandboxes"`
}

type sandboxYAML struct {
	Name     string                `yaml:"name"`
	Endpoint string                `yaml:"endpoint"`
	Home     yaml.Option[string]   `yaml:"home"`
	Network  yaml.Option[[]string] `yaml:"network"`
	Model    yaml.Option[string]   `yaml:"model"`
	APIKey   yaml.Option[string]   `yaml:"apiKey"`
}

// Parse converts the YAML entries into resolved sandbox configuration.
func Parse(rawYAML []byte) (*Config, error) {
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
	return &config, nil
}

// DefaultHome returns the home-relative path for a sandbox.
func DefaultHome(name Name) string {
	return "~/.cache/qwen-box/" + string(name)
}

func (s sandboxYAML) convert(name Name) (*Sandbox, error) {
	if strings.TrimSpace(s.Endpoint) == "" {
		return nil, errors.New("endpoint is required")
	}
	network, err := parseNetwork(s.Network.ToOption().Or(nil))
	if err != nil {
		return nil, fmt.Errorf("parseNetwork(): %w", err)
	}
	resolvedHome, err := utils.ResolveAbsPath(s.Home.ToOption().Or(DefaultHome(name)))
	if err != nil {
		return nil, fmt.Errorf("ResolveAbsPath(sandbox home): %w", err)
	}
	return &Sandbox{
		Home:     resolvedHome,
		Network:  network,
		Endpoint: s.Endpoint,
		Model:    s.Model.ToOption(),
		APIKey:   s.APIKey.ToOption(),
	}, nil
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
