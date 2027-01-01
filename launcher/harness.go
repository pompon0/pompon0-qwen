package launcher

import (
	"context"

	"github.com/pompon0/pompon0-qwen/launcher/containerinit"
	"github.com/pompon0/pompon0-qwen/settings"
	"github.com/pompon0/pompon0-qwen/tools"
)

func installHarness(ctx context.Context, hostTools tools.Tools, harness settings.Harness, version tools.NPMVersion) (tools.NPMInstallation, error) {
	switch harness {
	case settings.QwenCode:
		return containerinit.InstallQwen(ctx, hostTools, version)
	case settings.Codex:
		return containerinit.InstallCodex(ctx, hostTools, version)
	case settings.ClaudeCode:
		return containerinit.InstallClaude(ctx, hostTools, version)
	default:
		return tools.NPMInstallation{}, harness.Verify()
	}
}
