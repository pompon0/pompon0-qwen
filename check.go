package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pompon0/pompon0-qwen/tools"
	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/ns"
	"golang.org/x/sys/unix"
)

const sandboxLauncherPath utils.AbsPath = "/opt/qwen-box"

type capabilityKind string
type capabilityMask uint64

var checkedCapabilities = [...]capabilityKind{"CapInh", "CapPrm", "CapEff", "CapBnd", "CapAmb"}

// runHealthCheck checks sandbox isolation, tool startup, and network access from inside the container.
func runHealthCheck(ctx context.Context, request cmdHealthCheck, output io.Writer) error {
	logger := loggerFromContext(ctx)
	if _, err := os.Stat(request.Canary.String()); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			return errors.New("FAIL: host canary visible")
		}
		return fmt.Errorf("check host canary: %w", err)
	}
	logger.InfoContext(ctx, "host canary is hidden")

	var filesystem unix.Statfs_t
	if err := unix.Statfs("/usr", &filesystem); err != nil {
		return fmt.Errorf("inspect /usr: %w", err)
	}
	if filesystem.Flags&unix.ST_RDONLY == 0 {
		return errors.New("FAIL: /usr is not read-only")
	}
	logger.InfoContext(ctx, "system files are read-only", "path", "/usr")

	if err := verifyCapabilities(); err != nil {
		return err
	}
	logger.InfoContext(ctx, "all sandbox capability masks are empty")

	if err := probeNSCreation(ctx); err != nil {
		return err
	}
	logger.InfoContext(ctx, "child user and network namespaces work")

	cwd, err := utils.Getwd()
	if err != nil {
		return err
	}
	home, err := utils.UserHomeDir()
	if err != nil {
		return err
	}
	for _, path := range []utils.AbsPath{cwd, home, home.Join(".qwen")} {
		if err := probeWritableDirectory(path); err != nil {
			return err
		}
		logger.InfoContext(ctx, "directory is writable", "path", path)
	}

	executables, err := tools.Discover()
	if err != nil {
		return err
	}
	logger.InfoContext(ctx, "required executables are present")

	for _, check := range []struct {
		name    string
		command []string
	}{
		{name: "Node.js", command: []string{executables.Node.String(), "--version"}},
		{name: "Qwen", command: []string{executables.Node.String(), qwenInstallPath.Join(request.EntryPoint).String(), "--version"}},
	} {
		cmd := exec.CommandContext(ctx, check.command[0], check.command[1:]...)
		cmd.Stdout, cmd.Stderr = output, output
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("check %s version: %w", check.name, err)
		}
		logger.InfoContext(ctx, "version command succeeded", "tool", check.name)
	}

	if err := probeNetwork(ctx, request); err != nil {
		return err
	}
	logger.InfoContext(ctx, "egress probe passed for the configured network policy")
	return nil
}

// verifyCapabilities requires all five capability masks in /proc/self/status to be present and zero.
func verifyCapabilities() error {
	status, err := os.Open("/proc/self/status")
	if err != nil {
		return fmt.Errorf("Open(/proc/self/status): %w", err)
	}
	defer status.Close()

	seen := make(map[capabilityKind]capabilityMask, len(checkedCapabilities))
	scanner := bufio.NewScanner(status)
	for scanner.Scan() {
		name, value, found := strings.Cut(scanner.Text(), ":")
		if !found {
			continue
		}
		kind := capabilityKind(name)
		for _, expected := range checkedCapabilities {
			if kind != expected {
				continue
			}
			bits, err := strconv.ParseUint(strings.TrimSpace(value), 16, 64)
			if err != nil {
				return fmt.Errorf("FAIL: invalid %s capability mask", kind)
			}
			seen[kind] = capabilityMask(bits)
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	for _, kind := range checkedCapabilities {
		bits, present := seen[kind]
		if !present {
			return fmt.Errorf("FAIL: %s capability mask missing", kind)
		}
		if bits != 0 {
			return fmt.Errorf("FAIL: %s is nonzero", kind)
		}
	}
	return nil
}

// probeNSCreation starts a probe in new user and network namespaces with a single UID and GID mapping.
func probeNSCreation(ctx context.Context) error {
	attrs, err := rootNamespaceAttrs(ns.GetUser(), unix.CLONE_NEWUSER|unix.CLONE_NEWNET)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "/usr/bin/true")
	cmd.SysProcAttr = attrs
	return cmd.Run()
}

// probeWritableDirectory probes write access with a temporary file.
func probeWritableDirectory(path utils.AbsPath) error {
	file, err := os.CreateTemp(path.String(), ".qwen-box-probe-*")
	if err != nil {
		return fmt.Errorf("check writable directory %s: %w", path, err)
	}
	defer os.Remove(file.Name())
	return file.Close()
}

var blockedProbeAddresses = []netip.AddrPort{
	netip.MustParseAddrPort("198.18.0.1:9"),
	netip.MustParseAddrPort("[2001:db8::1]:9"),
}

var publicProbeAddresses = []netip.AddrPort{
	netip.MustParseAddrPort("1.1.1.1:443"),
	netip.MustParseAddrPort("[2606:4700:4700::1111]:443"),
}

// probeNetwork samples the egress expected for the sandbox's network permissions.
func probeNetwork(ctx context.Context, request cmdHealthCheck) error {
	if !request.AllowedPublic && !request.AllowedPrivate && len(request.Allowed) == 0 {
		links, err := net.Interfaces()
		if err != nil {
			return fmt.Errorf("Interfaces(): %w", err)
		}
		for _, link := range links {
			if link.Flags&net.FlagUp != 0 && link.Flags&net.FlagLoopback == 0 {
				return fmt.Errorf("FAIL: interface %s is up in an offline sandbox", link.Name)
			}
		}
	}
	var blocked []netip.AddrPort
	if !request.AllowedPrivate {
		blocked = append(blocked, blockedProbeAddresses...)
	}
	var reachable []netip.AddrPort
	if request.AllowedPublic {
		reachable = publicProbeAddresses
	} else {
		blocked = append(blocked, publicProbeAddresses...)
	}
	blocked = slices.DeleteFunc(blocked, func(address netip.AddrPort) bool {
		return slices.Contains(request.Allowed, address)
	})
	return probeEgress(ctx, blocked, reachable)
}

// probeTCP checks that a TCP connection can be established and closes it immediately.
func probeTCP(ctx context.Context, address netip.AddrPort) error {
	dialer := net.Dialer{Timeout: 8 * time.Second}
	connection, err := dialer.DialContext(ctx, "tcp", address.String())
	if err != nil {
		return err
	}
	return connection.Close()
}

// probeEgress expects every blocked destination to be rejected and, if allowed
// is nonempty, at least one allowed destination to be reachable.
func probeEgress(ctx context.Context, blocked, allowed []netip.AddrPort) error {
	for _, address := range blocked {
		err := probeTCP(ctx, address)
		if err == nil {
			return fmt.Errorf("FAIL: blocked destination %s was reachable", address)
		}
		if !errors.Is(err, unix.EACCES) && !errors.Is(err, unix.EPERM) && !errors.Is(err, unix.EHOSTUNREACH) && !errors.Is(err, unix.ENETUNREACH) {
			return fmt.Errorf("FAIL: blocked destination %s was not explicitly rejected: %w", address, err)
		}
	}
	if len(allowed) == 0 {
		return nil
	}
	var failures []error
	// A host may have only one working address family. Accept public connectivity
	// over either, while checking destination restrictions for both above.
	for _, address := range allowed {
		if err := probeTCP(ctx, address); err != nil {
			failures = append(failures, fmt.Errorf("probeTCP(%s): %w", address, err))
		} else {
			return nil
		}
	}
	return fmt.Errorf("FAIL: allowed TCP: %w", errors.Join(failures...))
}

// writeHostCanary creates the diagnostic file outside the container rootfs.
func writeHostCanary(directory utils.AbsPath) (utils.AbsPath, error) {
	canary := directory.Join("host-canary")
	if err := os.WriteFile(canary.String(), nil, 0o600); err != nil {
		return "", fmt.Errorf("WriteFile(host-canary): %w", err)
	}
	return canary, nil
}
