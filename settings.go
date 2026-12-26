package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/netip"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/tcp"
	"github.com/pompon0/pompon0-qwen/utils/yaml"
)

type sandboxName string

func DefaultSettingsPath(home utils.AbsPath){ return home.Join(".config/qwen-box/settings.yaml") }

var sandboxNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)

func parseSandboxName(value string) (sandboxName, error) {
	if !sandboxNamePattern.MatchString(value) {
		return "", fmt.Errorf("invalid sandbox name %q: use letters, digits, dots, underscores or hyphens, starting with a letter or digit", value)
	}
	return sandboxName(value), nil
}

type Settings map[sandboxName]*Sandbox

type Sandbox struct {
  //...
}

type settingsYAML struct {
	sandboxes []*sandboxYaml
}

type sandboxYAML struct {
	name     string
	home     utils.Option[string]
	network  []string             
	endpoint utils.Option[string]
	model    utils.Option[string]
	apiKey   utils.Option[string]
}

// loadSandboxSettings reads the named sandbox from the user's launcher settings.
func Parse(home utils.AbsPath, rawYaml []byte) (*Settings, error) {
	yaml, err := yaml.Unmarshal[settingsYaml](rawYaml)
	if err != nil {
		return sandboxSettings{}, fmt.Errorf("yaml.Unmarshal(%s): %w", path, err)
	}
	settings, ok := settingsFile.Sandboxes[name]
	if !ok {
		return sandboxSettings{}, fmt.Errorf("sandbox %q is not configured in %s", name, path)
	}
	return settings, nil
}

// homePath selects the host directory to mount as the sandbox's writable home.
func (s *SandboxSettings) Home(name sandboxName) (utils.AbsPath, error) {
	if home utils.NewAbsPath(
	configured := s.Home.Or("")
	if relative, ok := strings.CutPrefix(configured, "~/"); ok {
		return home.Join(relative), nil
	}
	if !filepath.IsAbs(configured) {
		return "", fmt.Errorf("sandbox home %q must be an absolute path or start with ~/", configured)
	}
	return utils.AbsPath(filepath.Clean(configured)), nil
}

// UnmarshalJSON parses one destination per list entry.
func (n *networkSettings) UnmarshalJSON(data []byte) error {
	var entries []string
	if err := json.Unmarshal(data, &entries); err != nil {
		return fmt.Errorf("Unmarshal(network): %w", err)
	}
	var network networkSettings
	for _, entry := range entries {
		entry = strings.TrimSpace(entry)
		switch entry {
		case "public":
			network.public = true
		case "private":
			network.private = true
		case "all":
			network.public, network.private = true, true
		default:
			if entry == "" || strings.ContainsRune(entry, ',') {
				return fmt.Errorf("network entry %q must specify one destination", entry)
			}
			endpoint, err := tcp.ParseHostPort(entry)
			if err != nil {
				return fmt.Errorf("ParseHostPort(%q): %w", entry, err)
			}
			switch endpoint.Hostname {
			case "all", "public", "private":
				return fmt.Errorf("network entry %q uses a keyword as a hostname", entry)
			}
			if address, err := netip.ParseAddr(endpoint.Hostname.String()); err == nil {
				endpoint.Hostname = tcp.Host(address.Unmap().String())
			}
			network.endpoints = append(network.endpoints, endpoint)
		}
	}
	if network.public && network.private {
		network.endpoints = nil
	} else {
		slices.SortFunc(network.endpoints, func(a, b tcp.HostPort) int {
			return cmp.Or(cmp.Compare(a.Hostname, b.Hostname), cmp.Compare(a.Port, b.Port))
		})
		network.endpoints = slices.Compact(network.endpoints)
	}
	*n = network
	return nil
}
