package config

import (
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/pompon0/pompon0-qwen/firewall"
	"github.com/pompon0/pompon0-qwen/settings"
	"github.com/pompon0/pompon0-qwen/terminal"
	"github.com/pompon0/pompon0-qwen/utils"
)

type Session struct {
	Canary       utils.AbsPath // The host canary should be absent inside the container.
	EntryPoint   string
	LaunchDevpts terminal.FilesystemID
	Selected     *settings.Sandbox
	Policy       firewall.Firewall
}

// Verify checks the host canary, Qwen entry point, and endpoint and network settings.
func (r Session) Verify() error {
	if !filepath.IsAbs(r.Canary.String()) || strings.ContainsRune(r.Canary.String(), 0) {
		return fmt.Errorf("host canary path %q must be an absolute path without NUL bytes", r.Canary)
	}
	if !filepath.IsLocal(r.EntryPoint) || strings.ContainsRune(r.EntryPoint, 0) {
		return fmt.Errorf("Qwen entry point %q must be relative to the installation directory and contain no NUL bytes", r.EntryPoint)
	}
	if r.Selected == nil {
		return fmt.Errorf("Qwen session requires a selected sandbox")
	}
	if r.LaunchDevpts == 0 {
		return fmt.Errorf("Qwen session requires the launcher's devpts filesystem ID")
	}
	if _, err := ModelsURL(r.Selected.Endpoint); err != nil {
		return err
	}
	if err := EffectiveAPIKey(r.Selected.APIKey).Verify(); err != nil {
		return err
	}
	if err := r.Policy.Verify(); err != nil {
		return fmt.Errorf("Verify(network policy): %w", err)
	}
	return nil
}

type Request struct {
	Session Session
	DryRun  bool
}

// Response reports the Qwen workload's exit status.
type Response struct {
	ExitCode int
}

// Verify checks the container request before dispatch.
func (r Request) Verify() error { return r.Session.Verify() }

// InstallPath is the container path for the read-only Qwen installation.
const InstallPath utils.AbsPath = "/opt/qwen-code"

// ModelsURL returns the model listing URL for the configured endpoint.
func ModelsURL(endpoint string) (url.URL, error) {
	base, err := url.Parse(endpoint)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Hostname() == "" {
		return url.URL{}, errors.New("model endpoint must be an absolute HTTP or HTTPS URL")
	}
	return *base.JoinPath("models"), nil
}

type APIKey string

func EffectiveAPIKey(configured utils.Option[string]) APIKey {
	key := configured.Or("")
	if key == "" {
		key = "missing"
	}
	return APIKey(key)
}

func (key APIKey) Verify() error {
	if strings.TrimSpace(string(key)) == "" || strings.ContainsAny(string(key), "\x00\r\n") {
		return errors.New("apiKey must be nonempty and contain no NUL bytes or line breaks")
	}
	return nil
}
