package containerinit

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"runtime"
	"strings"

	"github.com/pompon0/pompon0-qwen/endpoint"
	"github.com/pompon0/pompon0-qwen/launcher/containerinit/config"
	"github.com/pompon0/pompon0-qwen/tools"
)

// InstallClaude prepares the npm installation on the host.
func InstallClaude(ctx context.Context, hostTools tools.Tools, version tools.NPMVersion) (tools.NPMInstallation, error) {
	installation, err := hostTools.InstallNPMPackage(ctx, tools.NPMPackage{Name: "@anthropic-ai/claude-code", Bin: "claude", Version: version})
	if err != nil {
		return tools.NPMInstallation{}, err
	}
	entry, err := claudeEntryPoint(installation)
	if err != nil {
		return tools.NPMInstallation{}, err
	}
	installation.EntryPoint = entry
	return installation, nil
}

func claudeEntryPoint(installation tools.NPMInstallation) (string, error) {
	root, err := installation.Directory.OpenRoot()
	if err != nil {
		return "", fmt.Errorf("OpenRoot(Claude Code installation): %w", err)
	}
	defer root.Close()
	arch := runtime.GOARCH
	if arch == "amd64" {
		arch = "x64"
	}
	// Current npm releases install a native optional dependency. Use it
	// directly since npm lifecycle scripts are disabled in the host install.
	native := "node_modules/@anthropic-ai/claude-code-linux-" + arch + "/claude"
	info, err := root.Stat(native)
	if errors.Is(err, os.ErrNotExist) {
		// Older releases published an executable JavaScript entry point.
		target, linkErr := root.Readlink(installation.EntryPoint)
		if linkErr == nil && (strings.HasSuffix(target, ".js") || strings.HasSuffix(target, ".cjs")) {
			return installation.EntryPoint, nil
		}
	}
	if err != nil {
		return "", fmt.Errorf("Stat(Claude Code native entry point %s): %w", native, err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return "", fmt.Errorf("Claude Code entry point %s must be an executable regular file", native)
	}
	return native, nil
}

func runClaude(ctx context.Context, request config.Request, model string) (int, error) {
	selected := request.Session.Selected
	// Keep Claude on the configured gateway credential path when no key is needed.
	key := endpoint.APIKey(cmp.Or(selected.APIKey.Or(""), "missing"))
	api, err := selected.InferenceConfig()
	if err != nil {
		return 0, err
	}
	entry := config.InstallPath.Join(request.Session.EntryPoint)
	base := api.BaseURL
	if err := key.Verify(); err != nil {
		return 0, err
	}
	authVar := "ANTHROPIC_AUTH_TOKEN"
	if endpoint.AnthropicUsesAPIKey(base) {
		authVar = "ANTHROPIC_API_KEY"
	}
	if err := probeStartup(ctx, entry, "--version"); err != nil {
		return 0, fmt.Errorf("Run(claude-code startup probe): %w", err)
	}
	log.Printf("claude-code model: %q", model)
	if request.DryRun {
		return 0, nil
	}

	workload := Workload{
		Args: []string{
			entry.String(),
			"--model=" + model,
			"--dangerously-skip-permissions",
			"--settings", `{"sandbox":{"enabled":false}}`,
		},
		Env: []string{
			"ANTHROPIC_BASE_URL=" + base.String(),
			authVar + "=" + string(key),
			"ANTHROPIC_DEFAULT_HAIKU_MODEL=" + model,
			"ANTHROPIC_DEFAULT_SONNET_MODEL=" + model,
			"ANTHROPIC_DEFAULT_OPUS_MODEL=" + model,
			"ANTHROPIC_DEFAULT_FABLE_MODEL=" + model,
			"CLAUDE_CODE_SUBAGENT_MODEL=" + model,
			"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
			"DISABLE_AUTOUPDATER=1",
		},
	}
	return workload.Run(ctx)
}
