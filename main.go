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
	"os/exec"
	"os/signal"
	"slices"
	"strings"
	"syscall"

	"github.com/pompon0/pompon0-qwen/crun"
	"github.com/pompon0/pompon0-qwen/firewall"
	"github.com/pompon0/pompon0-qwen/host"
	"github.com/pompon0/pompon0-qwen/sandbox"
	"github.com/pompon0/pompon0-qwen/tools"
	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/ns"
	"github.com/pompon0/pompon0-qwen/utils/scope"
	"github.com/pompon0/pompon0-qwen/utils/tcp"
	"github.com/spf13/pflag"
)

// qwenInstallPath is the container path for the read-only Qwen installation.
const qwenInstallPath utils.AbsPath = "/opt/qwen-code"

// signalError reports a signal received directly by the launcher.
type signalError syscall.Signal

func (e signalError) Error() string { return fmt.Sprintf("received %s", syscall.Signal(e)) }

func (e signalError) ExitCode() int { return 128 + int(e) }

// exitCode extracts a shell exit code from an error chain.
func exitCode(err error) (int, bool) {
	exit, ok := errors.AsType[interface {
		error
		ExitCode() int
	}](err)
	if !ok {
		return 0, false
	}
	if processExit, ok := exit.(*exec.ExitError); ok {
		if status, ok := processExit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return 128 + int(status.Signal()), true
		}
	}
	return exit.ExitCode(), true
}

func main() {
	ctx := context.Background()
	arguments := os.Args[1:]
	if len(arguments) != 0 && arguments[0] == internalCommand {
		// Keep newly created files and directories private. Child processes inherit the mask.
		syscall.Umask(0o077)
		status, err := runInternal(ctx)
		if err != nil {
			slog.Error("sandbox failed", slog.Any("error", err))
			var ok bool
			if status, ok = exitCode(err); !ok {
				status = 1
			}
		}
		os.Exit(status)
	}

	err := runInterruptible(ctx, func(ctx context.Context) error {
		return startSandbox(ctx, arguments)
	})
	if err != nil {
		code, ok := exitCode(err)
		if !ok {
			code = 1
		}
		// The sandbox subprocess already reports errors before it exits.
		switch err.(type) {
		case *exec.ExitError, signalError:
			os.Exit(code)
		}
		slog.Error("sandbox failed", slog.Any("error", err))
		os.Exit(code)
	}
}

func runInterruptible(ctx context.Context, run func(context.Context) error) error {
	signals := make(chan os.Signal, 1)
	// Handle SIGTERM so cancellation can stop and reap children, join scoped
	// tasks, and remove temporary files before exiting. Linux does not normally
	// kill children when a parent exits. The container also needs explicit
	// removal if its attached CLI exits before the workload does.
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	return scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error {
			sig, err := utils.Recv(ctx, signals)
			if err != nil {
				return utils.IgnoreCancel(err)
			}
			return signalError(sig.(syscall.Signal))
		})
		return run(ctx)
	})
}

// runSandboxCommand parses and dispatches public commands inside the sandbox supervisor.
func runSandboxCommand(ctx context.Context, user ns.User, arguments []string) error {
	args, err := parseArgs(arguments)
	if err != nil {
		return err
	}
	switch args.Mode {
	case ModeQwen, ModeHealthCheck:
		if user.UID == 0 {
			return errors.New("run as your ordinary host user, without sudo")
		}
		hostConfig, err := host.DiscoverConfig()
		if err != nil {
			return err
		}
		allowed, hosts, err := args.Localnet.Resolve(ctx)
		if err != nil {
			return err
		}
		initMount, err := containerInitMount()
		if err != nil {
			return err
		}
		installation, err := hostConfig.Tools().InstallNPMPackage(ctx, tools.NPMPackage{
			Name:    "@qwen-code/qwen-code",
			Bin:     "qwen",
			Version: args.Version,
		})
		if err != nil {
			return err
		}
		var request cmdContainer
		if args.Mode == ModeHealthCheck {
			directory, err := os.MkdirTemp("/tmp", "qwen-box-health-check-")
			if err != nil {
				return fmt.Errorf("MkdirTemp(health check): %w", err)
			}
			defer os.RemoveAll(directory)
			runDir, err := utils.NewAbsPath(directory)
			if err != nil {
				return fmt.Errorf("NewAbsPath(health check directory): %w", err)
			}
			canary, err := writeHostCanary(runDir)
			if err != nil {
				return err
			}
			request.HealthCheck = utils.Some(cmdHealthCheck{Canary: canary, EntryPoint: installation.EntryPoint})
		} else {
			entryPoint := qwenInstallPath.Join(installation.EntryPoint)
			cmd := append([]string{hostConfig.Tools().Node.String(), entryPoint.String()}, args.Arguments...)
			request.Workload = utils.Some(mapSlice(cmd, func(arg string) commandArg { return commandArg(arg) }))
		}
		input, err := openInternalRequest(cmdInternal{Container: utils.Some(request)})
		if err != nil {
			return err
		}
		defer input.Close()
		mounts, err := workspaceMounts(hostConfig, map[utils.AbsPath]crun.Mount{
			qwenInstallPath:     {Host: utils.Some(installation.Directory)},
			sandboxLauncherPath: initMount,
		})
		if err != nil {
			return err
		}
		config := &sandbox.Config{
			Home:             hostConfig.Home(),
			WorkingDirectory: hostConfig.WD(),
			HostTools:        hostConfig.Tools(),
			User:             user,
			Firewall: firewall.Firewall{
				Blocked: firewall.LocalPrefixes,
				Allowed: allowed,
				// Setup GID 0 maps to the workload's original GID in its user namespace.
				PingGroupRange: utils.Some(firewall.PingGroupRange{Low: 0, High: 0}),
			},
			EtcHosts:    hosts,
			ExtraMounts: mounts,
			Files:       []*os.File{os.Stdin, os.Stdout, os.Stderr, internalConfigFD: input},
		}
		return config.Run(ctx, containerInitCommand())
	case ModeHelp:
		return printHelp(os.Stdout, args.Arguments)
	default:
		return fmt.Errorf("unknown launcher command %q", args.Mode)
	}
}

// runHealthCheckCommand runs the probe inside the workload container.
func runHealthCheckCommand(ctx context.Context, request cmdHealthCheck) error {
	ctx = withLogger(ctx, slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{})))
	return runHealthCheck(ctx, request.Canary, qwenInstallPath.Join(request.EntryPoint), os.Stdout)
}

type Mode string

const (
	ModeQwen        Mode = "qwen"
	ModeHealthCheck Mode = "health-check"
	ModeHelp        Mode = "help"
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
	case ModeQwen, ModeHealthCheck, ModeHelp:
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
	case ModeHelp:
		if len(positionals) > 1 {
			return Args{}, fmt.Errorf("help accepts at most one command")
		}
		if len(positionals) == 1 {
			switch Mode(positionals[0]) {
			case ModeQwen, ModeHealthCheck, ModeHelp:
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
Configure Qwen inside the sandbox. Its settings persist in ~/.cache/qwen-box/.qwen on the host.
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
		}
	}
	if _, err := fmt.Fprint(output, text); err != nil {
		return fmt.Errorf("print help: %w", err)
	}
	return nil
}
