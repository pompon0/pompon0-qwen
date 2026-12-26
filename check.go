package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pompon0/pompon0-qwen/firewall"
	"github.com/pompon0/pompon0-qwen/tools"
	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/ns"
	"golang.org/x/sys/unix"
)

const sandboxLauncherPath utils.AbsPath = "/opt/qwen-box"

type capabilityKind string
type capabilityMask uint64
type devptsFilesystemID uint64

var checkedCapabilities = [...]capabilityKind{"CapInh", "CapPrm", "CapEff", "CapBnd", "CapAmb"}

type healthCheckResult struct {
	node   utils.AbsPath
	models []string
}

// runHealthCheck checks sandbox isolation, tool startup, and network access, and returns the endpoint's model IDs.
func runHealthCheck(ctx context.Context, session qwenSessionConfig) (healthCheckResult, error) {
	if _, err := os.Stat(session.Canary.String()); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			return healthCheckResult{}, errors.New("FAIL: host canary visible")
		}
		return healthCheckResult{}, fmt.Errorf("check host canary: %w", err)
	}
	log.Printf("host canary is hidden")

	var filesystem unix.Statfs_t
	if err := unix.Statfs("/usr", &filesystem); err != nil {
		return healthCheckResult{}, fmt.Errorf("inspect /usr: %w", err)
	}
	if filesystem.Flags&unix.ST_RDONLY == 0 {
		return healthCheckResult{}, errors.New("FAIL: /usr is not read-only")
	}
	log.Printf("system files are read-only at /usr")

	if err := verifyCapabilities(); err != nil {
		return healthCheckResult{}, err
	}
	log.Printf("all sandbox capability masks are empty")

	if err := verifyTerminalIsolation(session.LaunchDevpts); err != nil {
		return healthCheckResult{}, fmt.Errorf("verifyTerminalIsolation(): %w", err)
	}
	log.Printf("sandbox terminal filesystem is isolated")

	if err := probeNSCreation(ctx); err != nil {
		return healthCheckResult{}, err
	}
	log.Printf("child user and network namespaces work")

	cwd, err := utils.Getwd()
	if err != nil {
		return healthCheckResult{}, err
	}
	home, err := utils.UserHomeDir()
	if err != nil {
		return healthCheckResult{}, err
	}
	for _, path := range []utils.AbsPath{cwd, home} {
		if err := probeWritableDirectory(path); err != nil {
			return healthCheckResult{}, err
		}
		log.Printf("directory %q is writable", path)
	}

	executables, err := tools.Discover(ctx)
	if err != nil {
		return healthCheckResult{}, fmt.Errorf("tools.Discover(): %w", err)
	}
	cmd := exec.CommandContext(ctx, executables.Node.String(), qwenInstallPath.Join(session.EntryPoint).String(), "--version")
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		return healthCheckResult{}, fmt.Errorf("check Qwen version: %w", err)
	}
	log.Printf("Qwen version command succeeded")

	if err := probeNetwork(ctx, session.Policy); err != nil {
		return healthCheckResult{}, err
	}
	log.Printf("network isolation checks passed")

	selected := session.Selected
	models, err := probeModels(ctx, selected.Endpoint, effectiveQwenAPIKey(selected.APIKey), selected.Model)
	if err != nil {
		return healthCheckResult{}, fmt.Errorf("probeModels(): %w", err)
	}
	log.Printf("model endpoint returned %d models %q", len(models), models)
	return healthCheckResult{node: executables.Node, models: models}, nil
}

// readDevptsFilesystemID reads st_dev, which identifies the filesystem containing /dev/pts.
func readDevptsFilesystemID() (devptsFilesystemID, error) {
	const path = "/dev/pts"
	var filesystem unix.Statfs_t
	if err := unix.Statfs(path, &filesystem); err != nil {
		return 0, fmt.Errorf("Statfs(%s): %w", path, err)
	}
	if filesystem.Type != unix.DEVPTS_SUPER_MAGIC {
		return 0, errors.New("/dev/pts must be a devpts filesystem")
	}
	var stat unix.Stat_t
	if err := unix.Stat(path, &stat); err != nil {
		return 0, fmt.Errorf("Stat(%s): %w", path, err)
	}
	return devptsFilesystemID(stat.Dev), nil
}

func verifyTerminalIsolation(launchDevpts devptsFilesystemID) error {
	sandboxDevpts, err := readDevptsFilesystemID()
	if err != nil {
		return err
	}
	if sandboxDevpts == launchDevpts {
		return fmt.Errorf("sandbox /dev/pts shares the launcher's devpts filesystem (st_dev=%d)", sandboxDevpts)
	}
	// crun requests a console when both input and output are terminals.
	stdin := int(os.Stdin.Fd())
	_, stdinErr := unix.IoctlGetTermios(stdin, unix.TCGETS)
	_, stdoutErr := unix.IoctlGetTermios(int(os.Stdout.Fd()), unix.TCGETS)
	if stdinErr != nil || stdoutErr != nil {
		return nil
	}
	var terminal unix.Stat_t
	if err := unix.Fstat(stdin, &terminal); err != nil {
		return fmt.Errorf("Fstat(container console): %w", err)
	}
	if devptsFilesystemID(terminal.Dev) != sandboxDevpts {
		return fmt.Errorf("container console (st_dev=%d) is outside the sandbox's /dev/pts (st_dev=%d)", terminal.Dev, sandboxDevpts)
	}
	return nil
}

func modelsURL(endpoint string) (url.URL, error) {
	base, err := url.Parse(endpoint)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Hostname() == "" {
		return url.URL{}, errors.New("model endpoint must be an absolute HTTP or HTTPS URL")
	}
	return *base.JoinPath("models"), nil
}

// probeModels lists models using the same API key as Qwen and checks for the configured model.
func probeModels(ctx context.Context, endpoint string, key qwenAPIKey, configured utils.Option[string]) ([]string, error) {
	target, err := modelsURL(endpoint)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("NewRequestWithContext(models): %w", err)
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Authorization", "Bearer "+string(key))
	client := http.Client{
		Timeout: 8 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	response, err := client.Do(request)
	if err != nil {
		// http.Client wraps transport errors with the full URL, which may contain a query token.
		if urlErr, ok := errors.AsType[*url.Error](err); ok {
			err = urlErr.Err
		}
		return nil, fmt.Errorf("GET models: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET models returned HTTP %d", response.StatusCode)
	}
	var list struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(&list); err != nil {
		return nil, fmt.Errorf("decode model list: %w", err)
	}
	if list.Data == nil {
		return nil, errors.New("model list response is missing its data array")
	}
	models := make([]string, len(list.Data))
	for i, model := range list.Data {
		if model.ID == "" {
			return nil, fmt.Errorf("model list entry %d has no ID", i)
		}
		models[i] = model.ID
	}
	if model, ok := configured.Get(); ok && !slices.Contains(models, model) {
		return nil, fmt.Errorf("configured model %q is missing from the endpoint model list %q", model, models)
	}
	return models, nil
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

// probeNetwork checks offline interfaces and samples blocked egress.
func probeNetwork(ctx context.Context, policy firewall.Firewall) error {
	if !policy.AllowedPublic && !policy.AllowedPrivate && len(policy.Allowed) == 0 {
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
	if !policy.AllowedPrivate {
		blocked = append(blocked, blockedProbeAddresses...)
	}
	blocked = slices.DeleteFunc(blocked, func(address netip.AddrPort) bool {
		return slices.Contains(policy.Allowed, address)
	})
	return probeEgress(ctx, blocked, nil)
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
