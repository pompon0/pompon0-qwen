//go:build linux

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/pompon0/pompon0-qwen/tools"
	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/scope"
	"github.com/pompon0/pompon0-qwen/utils/tcp"
	"github.com/spf13/pflag"
)

// codeError carries the shell exit status for a signal or a terminated workload.
type codeError int

func (e codeError) Error() string { return fmt.Sprintf("exit status %d", e) }

func (e codeError) exitCode() int { return int(e) }

func main() {
	ctx := context.Background()
	arguments := os.Args[1:]
	var mode Mode
	if len(arguments) != 0 {
		mode = Mode(arguments[0])
	}
	switch mode {
	case ModeSandbox, ModeContainerInit, ModeHealthCheckProbe:
		// Keep newly created files and directories private. Child processes
		// inherit the mask.
		syscall.Umask(0o077)
	}
	if mode == ModeContainerInit {
		status, err := runContainerInit(ctx, arguments[1:])
		if err != nil {
			slog.Error("container init failed", slog.Any("error", err))
			os.Exit(1)
		}
		os.Exit(status)
	}

	signals := make(chan os.Signal, 1)
	// Handle SIGTERM so cancellation can stop and reap children, join scoped
	// tasks, and remove temporary files before exiting. Linux does not normally
	// kill children when a parent exits. The container also needs explicit
	// removal if its attached CLI exits before the workload does.
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error {
			sig, err := utils.Recv(ctx, signals)
			if err != nil {
				return utils.IgnoreCancel(err)
			}
			return codeError(128 + int(sig.(syscall.Signal)))
		})
		switch mode {
		case ModeSandbox:
			return runSandboxCommand(ctx, arguments[1:])
		case ModeHealthCheckProbe:
			return runHealthCheckCommand(ctx, arguments)
		default:
			return startSandbox(ctx, arguments)
		}
	})
	if err != nil {
		// The sandbox subprocess already reports errors before it exits.
		if status, ok := err.(codeError); ok && mode != ModeSandbox && mode != ModeHealthCheckProbe {
			os.Exit(status.exitCode())
		}
		slog.Error("sandbox failed", slog.Any("error", err))
		if codeErr, ok := errors.AsType[codeError](err); ok {
			os.Exit(codeErr.exitCode())
		}
		os.Exit(1)
	}
}

// runSandboxCommand parses and dispatches public commands inside the sandbox supervisor.
func runSandboxCommand(ctx context.Context, arguments []string) error {
	args, err := parseArgs(arguments)
	if err != nil {
		return err
	}
	switch args.Mode {
	case ModeQwen, ModeHealthCheck:
		return runSandbox(ctx, args)
	case ModeHelp:
		return printHelp(os.Stdout, args.Arguments)
	default:
		return fmt.Errorf("unknown launcher command %q", args.Mode)
	}
}

// runHealthCheckCommand parses and runs the probe inside the workload container.
func runHealthCheckCommand(ctx context.Context, arguments []string) error {
	args, err := parseArgs(arguments)
	if err != nil {
		return err
	}
	if args.Mode == ModeHelp {
		return printHelp(os.Stdout, args.Arguments)
	}
	ctx = withLogger(ctx, slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{})))
	// The host canary should be absent inside the container.
	canary := args.Arguments[0]
	if !filepath.IsAbs(canary) {
		return fmt.Errorf("host canary path %q must be absolute", canary)
	}
	return runHealthCheck(ctx, utils.AbsPath(canary), tools.QwenInstallPath.Join(args.Arguments[1]), os.Stdout)
}

type Mode string

const (
	ModeQwen        Mode = "qwen"
	ModeHealthCheck Mode = "health-check"
	ModeHelp        Mode = "help"
	// The probe runs inside the sandbox and bypasses host configuration discovery.
	// It must never load project code, Qwen configuration, or hooks.
	ModeHealthCheckProbe Mode = "internal-health-check-probe"
	ModeSandbox          Mode = "internal-sandbox"
	ModeContainerInit    Mode = "internal-container-init"
)

// Localnet lists explicitly allowed TCP/UDP host:port destinations.
// Qwen settings cannot add entries.
type Localnet []tcp.HostPort

// Set parses the endpoints passed to --localnet.
func (localnet *Localnet) Set(value string) error {
	var res Localnet
	if value != "" {
		for entry := range strings.SplitSeq(value, ",") {
			hp, err := tcp.ParseHostPort(strings.TrimSpace(entry))
			if err != nil {
				return fmt.Errorf("parse localnet endpoint %q: %w", entry, err)
			}
			res = append(res, hp)
		}
	}
	*localnet = res
	return nil
}

func (localnet Localnet) String() string {
	entries := make([]string, len(localnet))
	for i, hp := range localnet {
		entries[i] = hp.String()
	}
	return strings.Join(entries, ",")
}

func (Localnet) Type() string { return "host:port,..." }

func dedupFunc[T comparable](s []T, cmp func(a, b T) int) []T {
	s = slices.Clone(s)
	slices.SortFunc(s, cmp)
	return slices.Compact(s)
}

// Resolve returns the firewall exceptions and the corresponding hosts file entries.
func (localnet Localnet) Resolve(ctx context.Context) ([]netip.AddrPort, map[tcp.Host][]netip.Addr, error) {
	var whitelist []netip.AddrPort
	dns := map[tcp.Host][]netip.Addr{}
	for _, hp := range localnet {
		addrPorts, err := hp.Resolve(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf("Resolve(%s): %w", hp, err)
		}
		whitelist = append(whitelist, addrPorts...)
		for _, addrPort := range addrPorts {
			dns[hp.Hostname] = append(dns[hp.Hostname], addrPort.Addr())
		}
	}
	whitelist = dedupFunc(whitelist, netip.AddrPort.Compare)
	for h, addrs := range dns {
		dns[h] = dedupFunc(addrs, netip.Addr.Compare)
	}
	return whitelist, dns, nil
}

type Args struct {
	Mode      Mode
	Version   tools.NPMVersion
	Localnet  Localnet
	Arguments []string
}

// parseArgs separates launcher options from the opaque Qwen arguments after --.
func parseArgs(arguments []string) (Args, error) {
	result := Args{Mode: ModeQwen, Version: "latest"}
	flags := pflag.NewFlagSet("qwen-box", pflag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.Var(&result.Version, "qwen-version", "Qwen npm version or dist-tag")
	flags.Var(&result.Localnet, "localnet", "Comma-separated TCP/UDP IP:port or DNS:port destinations allowed on local networks")
	help := flags.BoolP("help", "h", false, "Launcher command help")
	// The first -- separates launcher options from opaque Qwen arguments.
	var forwarded []string
	if separator := slices.Index(arguments, "--"); separator >= 0 {
		forwarded = slices.Clone(arguments[separator+1:])
		arguments = arguments[:separator]
	}
	if err := flags.Parse(arguments); err != nil {
		return Args{}, fmt.Errorf("parse launcher flags: %w", err)
	}
	positionals := flags.Args()
	// Select the mode before inspecting Qwen arguments, so prompt text that
	// happens to name a launcher command cannot change dispatch.
	if len(positionals) > 0 {
		result.Mode = Mode(positionals[0])
		positionals = positionals[1:]
	}

	switch result.Mode {
	case ModeQwen, ModeHealthCheck, ModeHealthCheckProbe, ModeHelp:
	default:
		return Args{}, fmt.Errorf("unknown launcher command %q", result.Mode)
	}
	if *help {
		if len(flags.Args()) > 0 {
			result.Arguments = []string{string(result.Mode)}
		}
		result.Mode = ModeHelp
		return result, nil
	}
	if result.Mode != ModeQwen && len(forwarded) > 0 {
		return Args{}, fmt.Errorf("%s accepts no Qwen arguments after --", result.Mode)
	}
	switch result.Mode {
	case ModeQwen:
		if len(positionals) != 0 {
			return Args{}, fmt.Errorf("Qwen arguments must follow --")
		}
		result.Arguments = forwarded
		return result, nil
	case ModeHealthCheck:
		if len(positionals) != 0 {
			return Args{}, fmt.Errorf("health-check accepts no positional arguments")
		}
	case ModeHealthCheckProbe:
		if len(positionals) != 2 {
			return Args{}, fmt.Errorf("%s requires HOST_CANARY and QWEN_ENTRY_POINT", result.Mode)
		}
		if !filepath.IsLocal(positionals[1]) {
			return Args{}, fmt.Errorf("Qwen entry point %q must be relative to the installation directory", positionals[1])
		}
	case ModeHelp:
		if len(positionals) > 1 {
			return Args{}, fmt.Errorf("help accepts at most one command")
		}
		if len(positionals) == 1 {
			switch Mode(positionals[0]) {
			case ModeQwen, ModeHealthCheck, ModeHealthCheckProbe, ModeHelp:
			default:
				return Args{}, fmt.Errorf("unknown help command %q", positionals[0])
			}
		}
	}
	result.Arguments = slices.Clone(positionals)
	return result, nil
}

// printHelp writes general usage or help for the requested command.
func printHelp(output io.Writer, arguments []string) error {
	text := `Run Qwen Code in a rootless Linux sandbox from a Git repository.

Usage:
  qwen-box [options] [qwen] [-- arguments...]
  qwen-box [options] health-check
  qwen-box help [command]

Commands:
  qwen             Run Qwen Code (default)
  health-check      Check sandbox isolation and Qwen installation
  help             Show launcher help

Options:
  --qwen-version VERSION  Qwen npm version or dist-tag (default latest)
  --localnet host:port,...  Allow listed TCP/UDP destinations through local network blocks
  -h, --help              Show launcher help

Use qwen-box help [command] for launcher command help.
Arguments after -- are forwarded to Qwen Code unchanged, including -h/--help.
The host resolves endpoint names before startup and writes them to sandbox /etc/hosts.
Other local network exceptions require --localnet; Qwen settings and arguments cannot grant them.

Requires crun, pasta, the containers-common seccomp profile, Node.js, and npm.
npm prepares the selected Qwen version on the host before the sandbox starts.
Launcher runs share writable Qwen state and caches, separately from manual runs.
Selected host ~/.qwen configuration entries are mounted read-only.
Configuration and packaging: https://github.com/pompon0/pompon0-qwen#readme
`
	if len(arguments) == 1 {
		switch Mode(arguments[0]) {
		case ModeQwen:
			text = `Usage: qwen-box [options] [qwen] [-- arguments...]

Run Qwen Code. All arguments after -- are forwarded unchanged,
including -h and --help. Use --localnet before -- to grant local TCP/UDP access;
Qwen configuration and arguments cannot change the firewall exceptions.
`
		case ModeHealthCheck:
			text = `Usage: qwen-box [options] health-check

Check filesystem, privileges, and networking isolation inside a fresh sandbox.
Verify Node.js and installation/execution of the selected Qwen version.
Use -h or --help after health-check to show this help.
`
		case ModeHealthCheckProbe:
			text = "Usage: qwen-box internal-health-check-probe HOST_CANARY QWEN_ENTRY_POINT\n"
		}
	}
	if _, err := fmt.Fprint(output, text); err != nil {
		return fmt.Errorf("print help: %w", err)
	}
	return nil
}
