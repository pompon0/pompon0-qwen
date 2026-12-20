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
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const sandboxLauncherPath = "/opt/qwen-box"

type capabilityKind string
type capabilityMask uint64

var checkedCapabilities = [...]capabilityKind{"CapInh", "CapPrm", "CapEff", "CapBnd", "CapAmb"}

// runHealthCheck checks sandbox isolation, tool startup, and network access from inside the container.
func runHealthCheck(ctx context.Context, version QwenVersion, canary string, output io.Writer) error {
	if _, err := os.Stat(canary); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			return errors.New("FAIL: host canary visible")
		}
		return fmt.Errorf("check host canary: %w", err)
	}
	var filesystem unix.Statfs_t
	if err := unix.Statfs("/usr", &filesystem); err != nil {
		return fmt.Errorf("inspect /usr: %w", err)
	}
	if filesystem.Flags&unix.ST_RDONLY == 0 {
		return errors.New("FAIL: /usr is not read-only")
	}
	status, err := os.Open("/proc/self/status")
	if err != nil {
		return err
	}
	err = verifyCapabilities(status)
	_ = status.Close()
	if err != nil {
		return err
	}
	if err := tryRunChildNS(ctx); err != nil {
		return err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("Getwd(): %w", err)
	}
	for _, path := range []string{cwd, filepath.Join(os.Getenv("HOME"), ".cache"), filepath.Join(os.Getenv("HOME"), ".qwen")} {
		if err := verifyWritableDirectory(path); err != nil {
			return err
		}
	}
	tools, err := discoverTools()
	if err != nil {
		return err
	}
	for _, command := range [][]string{{tools.Node, "--version"}, tools.qwenCommand(version, []string{"--version"})} {
		cmd := exec.CommandContext(ctx, command[0], command[1:]...)
		cmd.Stdout, cmd.Stderr = output, output
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("check %s version: %w", command[0], err)
		}
	}
	if err := verifyEgress(ctx, probeTCP); err != nil {
		return err
	}
	fmt.Fprintln(output, "PASS: denied destination rejected; public TCP works.")
	fmt.Fprintln(output, "PASS: host canary hidden; /usr read-only; writable project/cache/private Qwen state; no capabilities in the sandbox; child user and network namespaces work.")
	return nil
}

// verifyCapabilities requires all five capability masks in /proc/self/status to be present and zero.
func verifyCapabilities(status io.Reader) error {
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

// tryRunChildNS starts a probe in new user and network namespaces with a single UID and GID mapping.
func tryRunChildNS(ctx context.Context) error {
	// unshare(CLONE_NEWUSER) requires a single-threaded process, so testing it
	// directly could fail because of Go's runtime instead of sandbox restrictions.
	cmd := exec.CommandContext(ctx, "/usr/bin/true")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:                 unix.CLONE_NEWUSER | unix.CLONE_NEWNET,
		UidMappings:                []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
		GidMappings:                []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
		GidMappingsEnableSetgroups: false,
	}
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("create child user and network namespaces with a single-ID map: %w", err)
	}
	return nil
}

// verifyWritableDirectory probes write access with a temporary file.
func verifyWritableDirectory(path string) error {
	file, err := os.CreateTemp(path, ".qwen-health-check-*")
	if err != nil {
		return fmt.Errorf("check writable directory %s: %w", path, err)
	}
	defer os.Remove(file.Name())
	return file.Close()
}

type tcpProbe func(context.Context, netip.AddrPort) error

var deniedProbeAddress = netip.MustParseAddrPort("198.18.0.1:9")
var deniedIPv6ProbeAddress = netip.MustParseAddrPort("[2001:db8::1]:9")
var publicIPv6ProbeAddress = netip.MustParseAddrPort("[2606:4700:4700::1111]:443")

var publicProbeAddress = netip.MustParseAddrPort("1.1.1.1:443")

// probeTCP checks that a TCP connection can be established and closes it immediately.
func probeTCP(ctx context.Context, address netip.AddrPort) error {
	dialer := net.Dialer{Timeout: 8 * time.Second}
	connection, err := dialer.DialContext(ctx, "tcp", address.String())
	if err != nil {
		return err
	}
	return connection.Close()
}

// verifyEgress checks blocked destinations in both IP families and requires public access in at least one.
func verifyEgress(ctx context.Context, probe tcpProbe) error {
	for _, address := range []netip.AddrPort{deniedProbeAddress, deniedIPv6ProbeAddress} {
		err := probe(ctx, address)
		if err == nil {
			return fmt.Errorf("FAIL: blocked destination %s was reachable", address)
		}
		if !errors.Is(err, unix.EACCES) && !errors.Is(err, unix.EPERM) && !errors.Is(err, unix.EHOSTUNREACH) && !errors.Is(err, unix.ENETUNREACH) {
			return fmt.Errorf("FAIL: blocked destination %s was not explicitly rejected: %w", address, err)
		}
	}
	var failures []error
	// A host may have only one working address family. Accept public connectivity
	// over either, while checking destination restrictions for both above.
	for _, address := range []netip.AddrPort{publicProbeAddress, publicIPv6ProbeAddress} {
		if err := probe(ctx, address); err != nil {
			failures = append(failures, fmt.Errorf("probeTCP(%s): %w", address, err))
		} else {
			return nil
		}
	}
	return fmt.Errorf("FAIL: public TCP: %w", errors.Join(failures...))
}
