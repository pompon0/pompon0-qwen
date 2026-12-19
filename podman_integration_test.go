package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pompon0/pompon0-qwen/utils/scope"
	"golang.org/x/sys/unix"
)

func TestMain(m *testing.M) {
	// Podman executes the mounted test binary as the trusted network setup.
	// Use the production entry point before Go's test flag parser runs.
	if len(os.Args) > 1 && os.Args[1] == string(ModeNetworkSetup) {
		main()
		return
	}
	os.Exit(m.Run())
}

func TestPodmanIntegration(t *testing.T) {
	if os.Getenv("POMPON_PODMAN_INTEGRATION") != "1" {
		t.Skip("set POMPON_PODMAN_INTEGRATION=1 to test a live rootless Podman sandbox")
	}
	for _, name := range []string{"OPENAI_BASE_URL", "OPENAI_API_KEY", "OPENAI_MODEL"} {
		t.Setenv(name, "")
	}
	for _, test := range []struct {
		name, network string
		ipv4          bool
	}{
		{name: "IPv4", network: "tcp4", ipv4: true},
		{name: "IPv6", network: "tcp6"},
	} {
		t.Run(test.name, func(t *testing.T) {
			bind := integrationAddress(t, test.ipv4)
			server := func() *httptest.Server {
				t.Helper()
				listener, err := net.Listen(test.network, net.JoinHostPort(bind.String(), "0"))
				if err != nil {
					t.Fatal(err)
				}
				result := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "model endpoint") }))
				result.Listener.Close()
				result.Listener = listener
				result.Start()
				t.Cleanup(result.Close)
				return result
			}
			model, other := server(), server()
			modelAddress := netip.MustParseAddrPort(model.Listener.Addr().String())
			deniedAddress := netip.MustParseAddrPort(other.Listener.Addr().String())
			directory := t.TempDir()
			root := filepath.Join(directory, "run")
			config := Config{Project: filepath.Join(directory, "project"), Home: filepath.Join(directory, "home"), WorkingDirectory: filepath.Join(directory, "project/nested"), Tools: Tools{Podman: "/usr/bin/podman", Node: "/usr/bin/node", NPM: "/usr/bin/npm"}}
			for _, path := range []string{filepath.Join(config.Project, ".git"), config.WorkingDirectory, filepath.Join(config.Home, ".qwen"), filepath.Join(config.cacheDir(), "npm"), config.stateDir(), root} {
				if err := os.MkdirAll(path, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			for _, name := range []string{".qwen/settings.json", ".qwen/.env", ".qwen/oauth_creds.json", ".qwen/manual-session", "host-secret", ".cache/manual-cache"} {
				if err := os.WriteFile(filepath.Join(config.Home, name), []byte("host data"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := prepareQwenState(config.Home, config.stateDir()); err != nil {
				t.Fatal(err)
			}
			probeEnvironment := map[string]string{
				"POMPON_PODMAN_PROBE": "1",
				"POMPON_TEST_UID":     strconv.Itoa(os.Getuid()),
				"POMPON_TEST_GID":     strconv.Itoa(os.Getgid()),
				"POMPON_TEST_PROJECT": config.Project,
				"POMPON_TEST_CWD":     config.WorkingDirectory,
				"POMPON_TEST_MODEL":   modelAddress.String(),
				"POMPON_TEST_DENIED":  deniedAddress.String(),
				"POMPON_TEST_CANARY":  filepath.Join(root, "host-canary"),
			}
			invocation, err := parseArgs([]string{"--localnet=" + modelAddress.String(), "health-check"})
			if err != nil {
				t.Fatal(err)
			}
			config.Localnet, err = invocation.Localnet.Resolve(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			config.Hosts = hostEntries{"model.sandbox.test": {bind}}
			if err := writeRunFiles(root, config.Home, ModeHealthCheck, config.Hosts); err != nil {
				t.Fatal(err)
			}
			plan, err := buildSandbox(config, Args{Mode: ModeHealthCheck}, root)
			if err != nil {
				t.Fatal(err)
			}
			for key, value := range probeEnvironment {
				plan.RunArguments = slices.Insert(plan.RunArguments, 1, "--env", key+"="+value)
			}
			plan.Workload = []string{sandboxLauncherPath, "-test.run=^TestPodmanProbe$", "-test.v"}
			policy := newNetworkPolicy(config.Localnet)
			// Overlapping IPv4 and IPv6 ranges must remain valid policy inputs.
			policy.Blocked = append(slices.Clone(policy.Blocked), netip.PrefixFrom(bind, bind.BitLen()),
				netip.MustParsePrefix("10.0.0.0/9"), netip.MustParsePrefix("fd00::/8"))
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			if err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
				// Listen on the same allowed and denied ports for both protocols.
				for _, address := range []netip.AddrPort{modelAddress, deniedAddress} {
					connection, err := net.ListenPacket(strings.Replace(test.network, "tcp", "udp", 1), address.String())
					if err != nil {
						return fmt.Errorf("listen on UDP test port: %w", err)
					}
					defer connection.Close()
					s.SpawnBg(func() error {
						buffer := make([]byte, 4096)
						for {
							n, peer, err := connection.ReadFrom(buffer)
							if errors.Is(err, net.ErrClosed) {
								return nil
							}
							if err != nil {
								return fmt.Errorf("read UDP test packet: %w", err)
							}
							if _, err := connection.WriteTo(buffer[:n], peer); err != nil {
								return fmt.Errorf("echo UDP test packet: %w", err)
							}
						}
					})
				}
				return plan.Run(ctx, config.Tools, policy)
			}); err != nil {
				t.Fatal(err)
			}
			if data, err := os.ReadFile(filepath.Join(config.stateDir(), "oauth_creds.json")); err != nil || string(data) != "refreshed" {
				t.Fatalf("private credential refresh did not persist: %q, %v", data, err)
			}
			if data, err := os.ReadFile(filepath.Join(config.Home, ".qwen/oauth_creds.json")); err != nil || string(data) != "host data" {
				t.Fatalf("host credentials changed: %q, %v", data, err)
			}
			if _, err := os.Stat(filepath.Join(config.stateDir(), "tmp/session-probe")); err != nil {
				t.Fatalf("private session data did not persist: %v", err)
			}
			for _, name := range []string{"npm/shared-cache-probe", "go-build/shared-cache-probe"} {
				if data, err := os.ReadFile(filepath.Join(config.cacheDir(), name)); err != nil || string(data) != "cached" {
					t.Fatalf("cache writes did not persist on host: %q, %v", data, err)
				}
			}
			podman := podmanRun{executable: config.Tools.Podman, directory: plan.PodmanDirectory}
			err = podman.command(ctx, "container", "exists", string(plan.Name)).Run()
			if exited, ok := errors.AsType[*exec.ExitError](err); !ok || exited.ExitCode() != 1 {
				t.Fatalf("expected sandbox container to be absent, got %v", err)
			}
		})
	}
}

func integrationAddress(t *testing.T, ipv4 bool) netip.Addr {
	t.Helper()
	for _, address := range integrationAddresses(t) {
		if address.Is4() == ipv4 {
			return address
		}
	}
	t.Skip("host has no non-loopback unicast address for this family")
	return netip.Addr{}
}

func integrationAddresses(t *testing.T) []netip.Addr {
	t.Helper()
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	var ipv4, ipv6 netip.Addr
	for _, address := range addresses {
		prefix, err := netip.ParsePrefix(address.String())
		if err != nil || !prefix.Addr().IsGlobalUnicast() {
			continue
		}
		if prefix.Addr().Is4() && !ipv4.IsValid() {
			ipv4 = prefix.Addr()
		}
		if prefix.Addr().Is6() && !ipv6.IsValid() {
			ipv6 = prefix.Addr()
		}
	}
	return slices.DeleteFunc([]netip.Addr{ipv4, ipv6}, func(address netip.Addr) bool { return !address.IsValid() })
}

func TestPodmanProbe(t *testing.T) {
	if os.Getenv("POMPON_PODMAN_PROBE") != "1" {
		t.Skip("only executed inside the integration sandbox")
	}
	if strconv.Itoa(os.Getuid()) != os.Getenv("POMPON_TEST_UID") || strconv.Itoa(os.Getgid()) != os.Getenv("POMPON_TEST_GID") {
		t.Fatalf("sandbox did not preserve the caller's UID:GID, got %d:%d", os.Getuid(), os.Getgid())
	}
	status, err := os.Open("/proc/self/status")
	if err != nil {
		t.Fatal(err)
	}
	err = verifyCapabilities(status)
	status.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyChildUserNamespace(t.Context()); err != nil {
		t.Fatal(err)
	}
	var filesystem unix.Statfs_t
	tun, err := os.OpenFile("/dev/net/tun", os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("open passed-through TUN device: %v", err)
	}
	info, err := tun.Stat()
	_ = tun.Close()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		t.Fatalf("TUN device is not a character device: %v", err)
	}
	if err := unix.Statfs("/usr", &filesystem); err != nil {
		t.Fatal(err)
	}
	if filesystem.Flags&unix.ST_RDONLY == 0 {
		t.Fatal("host /usr is writable")
	}
	if err := unix.Statfs(filepath.Join(os.Getenv("POMPON_TEST_PROJECT"), ".git"), &filesystem); err != nil {
		t.Fatal(err)
	}
	if filesystem.Flags&unix.ST_RDONLY == 0 {
		t.Fatal("repository metadata is writable")
	}
	if err := os.WriteFile(filepath.Join(os.Getenv("POMPON_TEST_PROJECT"), ".git", "sandbox-write-probe"), []byte("probe"), 0o600); !errors.Is(err, unix.EROFS) {
		t.Fatalf("writing repository metadata must fail with EROFS: %v", err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if cwd != os.Getenv("POMPON_TEST_CWD") {
		t.Fatalf("sandbox working directory %q differs from host %q", cwd, os.Getenv("POMPON_TEST_CWD"))
	}
	for _, directory := range []string{cwd, filepath.Join(os.Getenv("HOME"), ".cache"), filepath.Join(os.Getenv("HOME"), ".qwen")} {
		if err := verifyWritableDirectory(directory); err != nil {
			t.Fatal(err)
		}
	}
	settings := filepath.Join(os.Getenv("HOME"), ".qwen/settings.json")
	if data, err := os.ReadFile(settings); err != nil || string(data) != "host data" {
		t.Fatalf("host Qwen settings are not shared: %q, %v", data, err)
	}
	if err := os.WriteFile(settings, []byte("changed"), 0o600); !errors.Is(err, unix.EROFS) {
		t.Fatalf("Qwen settings must be read-only: %v", err)
	}
	qwen := filepath.Join(os.Getenv("HOME"), ".qwen")
	if err := os.WriteFile(filepath.Join(qwen, ".env"), []byte("changed"), 0o600); !errors.Is(err, unix.EROFS) {
		t.Fatalf("Qwen environment must be read-only: %v", err)
	}
	if _, err := os.Stat(filepath.Join(qwen, "manual-session")); !os.IsNotExist(err) {
		t.Fatalf("manual Qwen session exposed: %v", err)
	}
	credential := filepath.Join(qwen, "oauth_creds.json")
	if data, err := os.ReadFile(credential); err != nil || string(data) != "host data" {
		t.Fatalf("credentials were not seeded: %q, %v", data, err)
	}
	// Token refreshes commonly replace a file by rename rather than truncating it.
	if err := os.WriteFile(credential+".tmp", []byte("refreshed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(credential+".tmp", credential); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(qwen, "tmp"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(qwen, "tmp/session-probe"), []byte("session"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(os.Getenv("HOME"), "host-secret")); !os.IsNotExist(err) {
		t.Fatalf("unrelated host home file exposed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(os.Getenv("HOME"), ".cache/manual-cache")); !os.IsNotExist(err) {
		t.Fatalf("manual host cache exposed: %v", err)
	}
	for _, cache := range []string{os.Getenv("NPM_CONFIG_CACHE"), filepath.Join(os.Getenv("HOME"), ".cache/go-build")} {
		if err := os.MkdirAll(cache, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cache, "shared-cache-probe"), []byte("cached"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(os.Getenv("POMPON_TEST_CANARY")); !os.IsNotExist(err) {
		t.Fatal("host-only path was exposed", err)
	}
	client := http.Client{Timeout: 3 * time.Second}
	model := netip.MustParseAddrPort(os.Getenv("POMPON_TEST_MODEL"))
	response, err := client.Get("http://" + net.JoinHostPort("model.sandbox.test", strconv.Itoa(int(model.Port()))))
	if err != nil {
		t.Fatal("selected model endpoint was blocked", err)
	}
	contents, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil || strings.TrimSpace(string(contents)) != "model endpoint" {
		t.Fatalf("invalid model response: %q, %v", contents, err)
	}
	if err := exchangeUDP(t.Context(), os.Getenv("POMPON_TEST_MODEL")); err != nil {
		t.Fatal("allowed UDP endpoint was blocked", err)
	}
	denied := netip.MustParseAddrPort(os.Getenv("POMPON_TEST_DENIED"))
	err = probeTCP(t.Context(), denied)
	if !errors.Is(err, unix.EACCES) && !errors.Is(err, unix.EPERM) && !errors.Is(err, unix.EHOSTUNREACH) && !errors.Is(err, unix.ENETUNREACH) {
		t.Fatalf("other host port was not explicitly rejected: %v", err)
	}
	err = exchangeUDP(t.Context(), denied.String())
	if !errors.Is(err, unix.EACCES) && !errors.Is(err, unix.EPERM) && !errors.Is(err, unix.EHOSTUNREACH) && !errors.Is(err, unix.ENETUNREACH) {
		t.Fatalf("other UDP host port was not explicitly rejected: %v", err)
	}
}

func exchangeUDP(ctx context.Context, address string) error {
	dialer := net.Dialer{Timeout: 3 * time.Second}
	connection, err := dialer.DialContext(ctx, "udp", address)
	if err != nil {
		return fmt.Errorf("dial UDP test endpoint: %w", err)
	}
	defer connection.Close()
	if err := connection.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		return fmt.Errorf("set UDP test deadline: %w", err)
	}
	const message = "localnet UDP probe"
	if _, err := connection.Write([]byte(message)); err != nil {
		return fmt.Errorf("send UDP test packet: %w", err)
	}
	buffer := make([]byte, 128)
	n, err := connection.Read(buffer)
	if err != nil {
		return fmt.Errorf("receive UDP test packet: %w", err)
	}
	if string(buffer[:n]) != message {
		return fmt.Errorf("unexpected UDP test response %q", buffer[:n])
	}
	return nil
}
