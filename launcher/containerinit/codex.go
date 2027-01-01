package containerinit

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"net/url"
	"slices"
	"strings"

	"github.com/pompon0/pompon0-qwen/endpoint"
	"github.com/pompon0/pompon0-qwen/launcher/containerinit/config"
	"github.com/pompon0/pompon0-qwen/tools"
)

// InstallCodex prepares the npm installation on the host.
func InstallCodex(ctx context.Context, hostTools tools.Tools, version tools.NPMVersion) (tools.NPMInstallation, error) {
	return hostTools.InstallNPMPackage(ctx, tools.NPMPackage{Name: "@openai/codex", Bin: "codex", Version: version})
}

func runCodex(ctx context.Context, request config.Request, model string) (int, error) {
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
	// Codex appends the route to base_url before adding provider query parameters.
	query, err := url.ParseQuery(base.RawQuery)
	if err != nil {
		return 0, fmt.Errorf("ParseQuery(Codex endpoint): %w", err)
	}
	params := make([]string, 0, len(query))
	for _, name := range slices.Sorted(maps.Keys(query)) {
		values := query[name]
		if len(values) != 1 {
			return 0, fmt.Errorf("Codex endpoint query parameter %q must have exactly one value", name)
		}
		params = append(params, fmt.Sprintf("%q=%q", url.QueryEscape(name), url.QueryEscape(values[0])))
	}
	base.RawQuery, base.ForceQuery = "", false
	base.Fragment, base.RawFragment = "", ""
	// A JSON-quoted URL uses escapes also accepted by TOML basic strings.
	quotedBase, err := json.Marshal(base.String())
	if err != nil {
		return 0, fmt.Errorf("Marshal(Codex endpoint): %w", err)
	}
	var credential string
	var env []string
	if key != "" {
		const keyEnv = "CODE_BOX_CODEX_API_KEY"
		credential = `, env_key="` + keyEnv + `"`
		env = []string{keyEnv + "=" + string(key)}
	}
	node := executables.Node
	if err := probeStartup(ctx, node, entry.String(), "--version"); err != nil {
		return 0, fmt.Errorf("Run(codex startup probe): %w", err)
	}
	log.Printf("codex model: %q", model)
	if request.DryRun {
		return 0, nil
	}

	workload := Workload{
		Args: []string{
			node.String(), entry.String(),
			"--model=" + model,
			"--dangerously-bypass-approvals-and-sandbox",
			"-c", `model_provider="code-box"`,
			"-c", `model_providers.code-box={name="Code Box", base_url=` + string(quotedBase) + credential +
				`, wire_api="responses", requires_openai_auth=false, supports_websockets=false, query_params={` +
				strings.Join(params, ", ") + "}}",
			"-c", "check_for_update_on_startup=false",
		},
		Env: env,
	}
	return workload.Run(ctx)
}
