package containerinit

import (
	"context"
	"fmt"
	"log"

	"github.com/pompon0/pompon0-qwen/endpoint"
	"github.com/pompon0/pompon0-qwen/launcher/containerinit/config"
	"github.com/pompon0/pompon0-qwen/tools"
)

// InstallQwen prepares the npm installation on the host.
func InstallQwen(ctx context.Context, hostTools tools.Tools, version tools.NPMVersion) (tools.NPMInstallation, error) {
	return hostTools.InstallNPMPackage(ctx, tools.NPMPackage{Name: "@qwen-code/qwen-code", Bin: "qwen", Version: version})
}

func runQwen(ctx context.Context, request config.Request, model string) (int, error) {
	selected := request.Session.Selected
	key := endpoint.APIKey(selected.APIKey.Or(""))
	api, err := selected.InferenceConfig()
	if err != nil {
		return 0, err
	}
	executables, err := tools.Discover(ctx)
	if err != nil {
		return 0, fmt.Errorf("tools.Discover(): %w", err)
	}
	entry := config.InstallPath.Join(request.Session.EntryPoint)
	base := api.BaseURL
	if err := key.Verify(); err != nil {
		return 0, err
	}
	// Qwen requires a credential value even when the endpoint accepts unauthenticated requests.
	if key == "" {
		key = "missing"
	}
	node := executables.Node
	if err := probeStartup(ctx, node, entry.String(), "--version"); err != nil {
		return 0, fmt.Errorf("Run(qwen-code startup probe): %w", err)
	}
	log.Printf("qwen-code model: %q", model)
	if request.DryRun {
		return 0, nil
	}

	args := []string{
		node.String(), entry.String(),
		"--model=" + model,
		"--approval-mode=yolo",
		"--sandbox=false",
	}
	var env []string
	switch api.Protocol {
	case endpoint.AnthropicMessages:
		args = append(args, "--auth-type", "anthropic")
		env = []string{
			"ANTHROPIC_BASE_URL=" + base.String(),
			"ANTHROPIC_API_KEY=" + string(key),
		}
	case endpoint.OpenAIResponses:
		args = append(args, "--auth-type", "openai-responses", "--openai-base-url", base.String(), "--openai-api-key="+string(key))
	case endpoint.OpenAIChatCompletions:
		args = append(args, "--auth-type", "openai", "--openai-base-url", base.String(), "--openai-api-key="+string(key))
	default:
		return 0, fmt.Errorf("unsupported Qwen protocol %q", api.Protocol)
	}
	workload := Workload{Args: args, Env: env}
	return workload.Run(ctx)
}
