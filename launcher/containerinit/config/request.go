package config

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/pompon0/pompon0-qwen/endpoint"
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

// Verify checks the host canary, harness entry point, and endpoint and network settings.
func (r Session) Verify() error {
	if !filepath.IsAbs(r.Canary.String()) || strings.ContainsRune(r.Canary.String(), 0) {
		return fmt.Errorf("host canary path %q must be an absolute path without NUL bytes", r.Canary)
	}
	if !filepath.IsLocal(r.EntryPoint) || strings.ContainsRune(r.EntryPoint, 0) {
		return fmt.Errorf("harness entry point %q must be relative to the installation directory and contain no NUL bytes", r.EntryPoint)
	}
	if r.Selected == nil {
		return fmt.Errorf("harness session requires a selected sandbox")
	}
	if r.LaunchDevpts == 0 {
		return fmt.Errorf("harness session requires the launcher's devpts filesystem ID")
	}
	if _, err := r.Selected.InferenceConfig(); err != nil {
		return err
	}
	if k,ok := r.Selected.APIKey.Get(); ok {
		if err := endpoint.APIKey(k).Verify(); err != nil {
			return err
		}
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

// Response reports the harness workload's exit status.
type Response struct {
	ExitCode int
}

// Verify checks the container request before dispatch.
func (r Request) Verify() error { return r.Session.Verify() }

// InstallPath is the container path for the read-only harness installation.
const InstallPath utils.AbsPath = "/opt/code-box-harness"
