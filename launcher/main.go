//go:build linux

package launcher

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/netip"
	"os"
	"slices"

	"github.com/pompon0/pompon0-qwen/crun"
	"github.com/pompon0/pompon0-qwen/firewall"
	"github.com/pompon0/pompon0-qwen/host"
	"github.com/pompon0/pompon0-qwen/internal/entrypoint"
	"github.com/pompon0/pompon0-qwen/launcher/containerinit"
	initconfig "github.com/pompon0/pompon0-qwen/launcher/containerinit/config"
	"github.com/pompon0/pompon0-qwen/launcher/request"
	"github.com/pompon0/pompon0-qwen/sandbox"
	"github.com/pompon0/pompon0-qwen/settings"
	"github.com/pompon0/pompon0-qwen/terminal"
	"github.com/pompon0/pompon0-qwen/tools"
	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/tcp"
	"github.com/spf13/pflag"
)

// run prepares a sandbox from inside the setup namespaces.
func run(ctx context.Context, launch request.Launch) (initconfig.Response, error) {
	var empty initconfig.Response
	user := launch.User
	args, err := parseArgs(mapSlice(launch.Arguments, func(arg request.Argument) string { return string(arg) }))
	if err != nil {
		return empty, err
	}
	if args.Help {
		return empty, printHelp(os.Stdout, args.DryRun)
	}
	if user.UID == 0 {
		return empty, errors.New("run as your ordinary host user, without sudo")
	}
	username, err := user.LookupUsername()
	if err != nil {
		return empty, fmt.Errorf("LookupUsername(): %w", err)
	}
	hostConfig, err := host.DiscoverConfig(ctx)
	if err != nil {
		return empty, err
	}
	settingsPath, err := utils.ResolveAbsPath(settings.DefaultPath)
	if err != nil {
		return empty, fmt.Errorf("ResolveAbsPath(%s): %w", settings.DefaultPath, err)
	}
	data, err := settingsPath.ReadFile()
	if err != nil {
		return empty, fmt.Errorf("ReadFile(%s): %w", settingsPath, err)
	}
	configured, err := settings.Parse(data)
	if err != nil {
		return empty, fmt.Errorf("Parse(%s): %w", settingsPath, err)
	}
	selected, ok := configured[args.Sandbox]
	if !ok {
		return empty, fmt.Errorf("sandbox %q is not configured in %s", args.Sandbox, settingsPath)
	}
	network := selected.Network
	allowed, hosts, err := resolveEndpoints(ctx, network.Endpoints)
	if err != nil {
		return empty, err
	}
	log.Printf("preparing %s %s for sandbox %q", selected.Harness, args.Version.String(), args.Sandbox)
	installation, err := installHarness(ctx, hostConfig.Tools(), selected.Harness, args.Version)
	if err != nil {
		return empty, err
	}
	policy := firewall.Firewall{
		AllowedPublic:  network.AllowedPublic,
		AllowedPrivate: network.AllowedPrivate,
		Allowed:        allowed,
	}
	var networkFirewall utils.Option[firewall.Firewall]
	if policy.AllowedPublic || policy.AllowedPrivate || len(policy.Allowed) > 0 {
		networkFirewall = utils.Some(policy)
	}
	streams := terminal.StdTerminal()
	directory, err := os.MkdirTemp("/tmp", "code-box-health-check-")
	if err != nil {
		return empty, fmt.Errorf("MkdirTemp(health check): %w", err)
	}
	defer os.RemoveAll(directory)
	runDir, err := utils.ResolveAbsPath(directory)
	if err != nil {
		return empty, fmt.Errorf("ResolveAbsPath(health check directory): %w", err)
	}
	canary, err := writeHostCanary(runDir)
	if err != nil {
		return empty, err
	}
	launchDevpts, err := terminal.ReadDevPtsFilesystemID()
	if err != nil {
		return empty, fmt.Errorf("ReadDevPtsFilesystemID(launcher): %w", err)
	}
	initRequest := initconfig.Request{
		DryRun: args.DryRun,
		Session: initconfig.Session{
			Canary:       canary,
			EntryPoint:   installation.EntryPoint,
			LaunchDevpts: launchDevpts,
			Selected:     selected,
			Policy:       policy,
		},
	}
	executable, err := launcherMount()
	if err != nil {
		return empty, err
	}
	mounts, err := workspaceMounts(hostConfig, selected.Home, map[utils.AbsPath]crun.Mount{
		initconfig.InstallPath: {Host: utils.Some(installation.Directory)},
		sandboxLauncherPath:    executable,
	})
	if err != nil {
		return empty, err
	}
	config := &sandbox.Config{
		Home:             hostConfig.Home(),
		WorkingDirectory: hostConfig.WD(),
		HostTools:        hostConfig.Tools(),
		User:             user,
		Username:         username,
		Firewall:         networkFirewall,
		EtcHosts:         hosts,
		ExtraMounts:      mounts,
	}
	log.Printf("starting sandbox %q", args.Sandbox)
	config.Files = []*os.File{streams[0], streams[1], streams[2]}
	response, files, err := containerinit.Entrypoint.Launch(ctx, initRequest, nil, func(ctx context.Context, call entrypoint.Call) error {
		return config.RunEntrypoint(ctx, []string{sandboxLauncherPath.String()}, call)
	})
	for _, file := range files {
		file.Close()
	}
	return response, err
}

func mapSlice[S, T any](s []S, f func(S) T) []T {
	t := make([]T, len(s))
	for i := range s {
		t[i] = f(s[i])
	}
	return t
}

func dedupFunc[T comparable](s []T, cmp func(a, b T) int) []T {
	s = slices.Clone(s)
	slices.SortFunc(s, cmp)
	return slices.Compact(s)
}

// resolveEndpoints returns firewall exceptions and their corresponding hosts file entries.
func resolveEndpoints(ctx context.Context, endpoints []tcp.HostPort) ([]netip.AddrPort, map[tcp.Host][]netip.Addr, error) {
	var whitelist []netip.AddrPort
	dns := map[tcp.Host][]netip.Addr{}
	for _, hp := range endpoints {
		addrPorts, err := hp.Resolve(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf("Resolve(%s): %w", hp, err)
		}
		if len(addrPorts) == 0 {
			return nil, nil, fmt.Errorf("endpoint %s resolved to no addresses", hp)
		}
		whitelist = append(whitelist, addrPorts...)
		hostname := hp.Hostname
		if address, err := netip.ParseAddr(hostname.String()); err == nil {
			hostname = tcp.Host(address.Unmap().String())
		}
		for _, addrPort := range addrPorts {
			dns[hostname] = append(dns[hostname], addrPort.Addr())
		}
	}
	whitelist = dedupFunc(whitelist, netip.AddrPort.Compare)
	for h, addrs := range dns {
		dns[h] = dedupFunc(addrs, netip.Addr.Compare)
	}
	return whitelist, dns, nil
}

type Args struct {
	Help    bool
	DryRun  bool
	Version tools.NPMVersion
	Sandbox settings.Name
}

// parseArgs reads launcher options and the sandbox name.
func parseArgs(arguments []string) (Args, error) {
	result := Args{Version: "latest"}
	flags := pflag.NewFlagSet("code-box", pflag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.Var(&result.Version, "harness-version", "Harness npm version or dist-tag")
	flags.BoolVarP(&result.Help, "help", "h", false, "Show launcher help")
	flags.BoolVar(&result.DryRun, "dryrun", false, "Run startup checks without starting a harness session")
	if err := flags.Parse(arguments); err != nil {
		return Args{}, fmt.Errorf("parse launcher flags: %w", err)
	}
	if result.Help {
		return result, nil
	}
	positionals := flags.Args()
	if len(positionals) == 0 {
		return Args{}, errors.New("sandbox name is required")
	}
	if len(positionals) > 1 {
		return Args{}, errors.New("expected one sandbox name")
	}
	name, err := settings.ParseName(positionals[0])
	if err != nil {
		return Args{}, err
	}
	result.Sandbox = name
	return result, nil
}

// printHelp writes general usage or help for --dryrun.
func printHelp(output io.Writer, dryRun bool) error {
	text := `Run Qwen Code, Claude Code, or Codex in a rootless Linux sandbox from a Git repository.

Usage:
  code-box [options] SANDBOX

Options:
  --harness-version VERSION  Harness npm version or dist-tag (default latest)
  --dryrun                Run startup checks without starting a harness session
  -h, --help              Show launcher help

Define each sandbox in ` + settings.DefaultPath + `. Its network list accepts
public, private, all, and TCP/UDP host:port endpoints. Allow access to the configured endpoint.

Requires crun 1.32 or later, pasta, the containers-common seccomp profile, Node.js 22 or later, and npm.
npm prepares the selected harness version on the host before the sandbox starts.
Each sandbox keeps its own writable home at ~/.cache/code-box/SANDBOX by default.
Set harness to qwen-code (default), claude-code, or codex.
Set url to the API base URL and protocol to openai-chat-completions,
openai-responses, or anthropic-messages. Qwen supports all three, Claude
supports anthropic-messages, and Codex supports openai-responses.
If model is omitted, the first listed model is used.
Configuration and packaging: https://github.com/pompon0/pompon0-qwen#readme
`
	if dryRun {
		text = `Usage: code-box [options] --dryrun SANDBOX

Check filesystem, privileges, and networking isolation inside a fresh sandbox.
Run the selected harness version command.
List models from the configured endpoint and check that the configured model is listed.
Exit before launching the interactive harness session.
Network probes follow the selected sandbox's configuration.
`
	}
	if _, err := fmt.Fprint(output, text); err != nil {
		return fmt.Errorf("print help: %w", err)
	}
	return nil
}
