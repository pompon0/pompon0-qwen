//go:build linux

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"syscall"

	"github.com/pompon0/pompon0-qwen/crun"
	"github.com/pompon0/pompon0-qwen/firewall"
	"github.com/pompon0/pompon0-qwen/host"
	"github.com/pompon0/pompon0-qwen/sandbox"
	"github.com/pompon0/pompon0-qwen/settings"
	"github.com/pompon0/pompon0-qwen/terminal"
	"github.com/pompon0/pompon0-qwen/tools"
	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/ns"
	"github.com/pompon0/pompon0-qwen/utils/scope"
	"github.com/pompon0/pompon0-qwen/utils/tcp"
	"github.com/spf13/pflag"
	"golang.org/x/sys/unix"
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
	internal := len(arguments) != 0 && arguments[0] == internalFlag
	origin := hostLogOrigin
	if internal {
		origin = launcherLogOrigin
		// Only the container init runs as PID 1. The setup supervisor shares the host PID namespace.
		if os.Getpid() == 1 {
			origin = containerLogOrigin
		}
	}
	log.SetPrefix("origin=" + string(origin) + " ")
	if err := markInheritedFilesCloseOnExec(); err != nil {
		log.Printf("%v", err)
		os.Exit(1)
	}
	if internal {
		// Keep newly created files and directories private. Child processes inherit the mask.
		syscall.Umask(0o077)
		status, err := runInternal(ctx)
		if err != nil {
			log.Printf("%v", err)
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
		log.Printf("%v", err)
		os.Exit(code)
	}
}

// markInheritedFilesCloseOnExec marks every open FD above stderr at startup.
// Close-on-exec leaves the FD usable in this process and closes it when a child
// execs another program. Go's exec.Cmd can otherwise pass through inherited FDs
// even when they are absent from ExtraFiles.
//
// The sweep only affects FDs that are already open. Go's file, pipe, and socket
// APIs set close-on-exec when creating FDs. Raw syscalls must request it
// atomically, such as with O_CLOEXEC, MFD_CLOEXEC, or MSG_CMSG_CLOEXEC.
//
// On Linux, Go creates the child with clone or clone3. The child remaps its
// descriptors before calling execve. ExtraFiles[i] becomes FD 3+i, regardless
// of its number in the parent. The child moves any FDs it still needs out of the
// way, then uses dup3 with flags 0 to map each FD without close-on-exec. If an FD
// is already at its target number, the child clears close-on-exec on it directly.
// The parent's descriptor table stays untouched.
//
// The launcher uses the first ExtraFiles slot for the internal request. The
// receiving process marks FD 3 again at startup, then reads and closes it.
func markInheritedFilesCloseOnExec() error {
	if err := unix.CloseRange(3, ^uint(0), unix.CLOSE_RANGE_CLOEXEC); err != nil {
		return fmt.Errorf("CloseRange(inherited descriptors, CLOEXEC): %w", err)
	}
	return nil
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
	if args.Help {
		return printHelp(os.Stdout, args.DryRun)
	}
	if user.UID == 0 {
		return errors.New("run as your ordinary host user, without sudo")
	}
	username, err := user.LookupUsername()
	if err != nil {
		return fmt.Errorf("LookupUsername(): %w", err)
	}
	hostConfig, err := host.DiscoverConfig(ctx)
	if err != nil {
		return err
	}
	settingsPath, err := utils.ResolveAbsPath(settings.DefaultPath)
	if err != nil {
		return fmt.Errorf("ResolveAbsPath(%s): %w", settings.DefaultPath, err)
	}
	data, err := settingsPath.ReadFile()
	if err != nil {
		return fmt.Errorf("ReadFile(%s): %w", settingsPath, err)
	}
	configured, err := settings.Parse(data)
	if err != nil {
		return fmt.Errorf("Parse(%s): %w", settingsPath, err)
	}
	selected, ok := configured[args.Sandbox]
	if !ok {
		return fmt.Errorf("sandbox %q is not configured in %s", args.Sandbox, settingsPath)
	}
	network := selected.Network
	allowed, hosts, err := resolveEndpoints(ctx, network.Endpoints)
	if err != nil {
		return err
	}
	initMount, err := containerInitMount()
	if err != nil {
		return err
	}
	log.Printf("preparing Qwen Code %s for sandbox %q", args.Version.String(), args.Sandbox)
	installation, err := hostConfig.Tools().InstallNPMPackage(ctx, tools.NPMPackage{
		Name:    "@qwen-code/qwen-code",
		Bin:     "qwen",
		Version: args.Version,
	})
	if err != nil {
		return err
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
	directory, err := os.MkdirTemp("/tmp", "qwen-box-health-check-")
	if err != nil {
		return fmt.Errorf("MkdirTemp(health check): %w", err)
	}
	defer os.RemoveAll(directory)
	runDir, err := utils.ResolveAbsPath(directory)
	if err != nil {
		return fmt.Errorf("ResolveAbsPath(health check directory): %w", err)
	}
	canary, err := writeHostCanary(runDir)
	if err != nil {
		return err
	}
	launchDevpts, err := terminal.ReadDevPtsFilesystemID()
	if err != nil {
		return fmt.Errorf("ReadDevPtsFilesystemID(launcher): %w", err)
	}
	request := cmdContainer{
		DryRun: args.DryRun,
		Session: qwenSessionConfig{
			Canary:       canary,
			EntryPoint:   installation.EntryPoint,
			LaunchDevpts: launchDevpts,
			Selected:     selected,
			Policy:       policy,
		},
	}
	mounts, err := workspaceMounts(hostConfig, selected.Home, map[utils.AbsPath]crun.Mount{
		qwenInstallPath:     {Host: utils.Some(installation.Directory)},
		sandboxLauncherPath: initMount,
	})
	if err != nil {
		return err
	}
	input, err := request.openRequest()
	if err != nil {
		return err
	}
	defer input.Close()
	config := &sandbox.Config{
		Home:             hostConfig.Home(),
		WorkingDirectory: hostConfig.WD(),
		HostTools:        hostConfig.Tools(),
		User:             user,
		Username:         username,
		Firewall:         networkFirewall,
		EtcHosts:         hosts,
		ExtraMounts:      mounts,
		Files:            []*os.File{streams[0], streams[1], streams[2], input},
	}
	log.Printf("starting sandbox %q", args.Sandbox)
	return config.Run(ctx, containerInitCommand())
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
	flags := pflag.NewFlagSet("qwen-box", pflag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.Var(&result.Version, "qwen-version", "Qwen npm version or dist-tag")
	flags.BoolVarP(&result.Help, "help", "h", false, "Show launcher help")
	flags.BoolVar(&result.DryRun, "dryrun", false, "Run startup checks without starting a Qwen session")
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
	text := `Run Qwen Code in a rootless Linux sandbox from a Git repository.

Usage:
  qwen-box [options] SANDBOX

Options:
  --qwen-version VERSION  Qwen npm version or dist-tag (default latest)
  --dryrun                Run startup checks without starting a Qwen session
  -h, --help              Show launcher help

Define each sandbox in ` + settings.DefaultPath + `. Its network list accepts
public, private, all, and TCP/UDP host:port endpoints. Allow access to the configured endpoint.

Requires crun 1.32 or later, pasta, the containers-common seccomp profile, Node.js 22 or later, and npm.
npm prepares the selected Qwen version on the host before the sandbox starts.
Each sandbox keeps its own writable home at ~/.cache/qwen-box/SANDBOX by default.
Each sandbox requires an OpenAI-compatible endpoint. If model is omitted, the launcher selects the first model it lists.
Configuration and packaging: https://github.com/pompon0/pompon0-qwen#readme
`
	if dryRun {
		text = `Usage: qwen-box [options] --dryrun SANDBOX

Check filesystem, privileges, and networking isolation inside a fresh sandbox.
Run the selected Qwen version with Node.js.
List models from the configured endpoint and check that the configured model is listed.
Exit before launching the interactive Qwen session.
Network probes follow the selected sandbox's configuration.
`
	}
	if _, err := fmt.Fprint(output, text); err != nil {
		return fmt.Errorf("print help: %w", err)
	}
	return nil
}
