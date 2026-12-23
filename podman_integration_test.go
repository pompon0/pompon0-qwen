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
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pompon0/pompon0-qwen/tools"
	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/scope"
	"github.com/pompon0/pompon0-qwen/utils/tcp"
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

const integrationModelHost tcp.Host = "model.sandbox.test"

func TestPodmanIntegration(t *testing.T) {
	if os.Getenv("POMPON_PODMAN_INTEGRATION") != "1" {
		t.Skip("set POMPON_PODMAN_INTEGRATION=1 to test a live rootless Podman sandbox")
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
			directory := testTempDir(t)
			root := directory.Join("run")
			installation := root.Join("qwen")
			config := Config{Project: directory.Join("project"), Home: directory.Join("home"), WorkingDirectory: directory.Join("project/nested"), Tools: tools.Tools{Podman: "/usr/bin/podman", Node: "/usr/bin/node", NPM: "/usr/bin/npm"}}
			for _, path := range []utils.AbsPath{config.Project.Join(".git"), config.WorkingDirectory, config.Home.Join(".qwen"), config.Home.Join(".cache"), config.sandboxHome(), installation} {
				if _, err := path.MkdirAll(0o700); err != nil {
					t.Fatal(err)
				}
			}
			for _, name := range []string{".qwen/settings.json", ".qwen/.env", ".qwen/manual-session", "host-secret", ".cache/manual-cache"} {
				if err := os.WriteFile(config.Home.Join(name).String(), []byte("host data"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(installation.Join("installation-probe").String(), []byte("installation"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := tools.PrepareQwenState(config.sandboxHome()); err != nil {
				t.Fatal(err)
			}
			workload := []string{
				"/usr/bin/env",
				"POMPON_PODMAN_PROBE=1",
				"POMPON_TEST_UID=" + strconv.Itoa(os.Getuid()),
				"POMPON_TEST_GID=" + strconv.Itoa(os.Getgid()),
				"POMPON_TEST_PROJECT=" + config.Project.String(),
				"POMPON_TEST_CWD=" + config.WorkingDirectory.String(),
				"POMPON_TEST_MODEL=" + modelAddress.String(),
				"POMPON_TEST_DENIED=" + deniedAddress.String(),
				"POMPON_TEST_CANARY=" + root.Join("host-canary").String(),
				sandboxLauncherPath.String(), "-test.run=^TestPodmanProbe$", "-test.v",
			}
			invocation, err := parseArgs([]string{"--localnet=" + modelAddress.String(), "health-check"})
			if err != nil {
				t.Fatal(err)
			}
			config.Localnet, config.Hosts, err = invocation.Localnet.Resolve(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			config.Hosts[integrationModelHost] = []netip.Addr{bind}
			if err := writeRunFiles(root, config.Home, ModeHealthCheck, config.Hosts); err != nil {
				t.Fatal(err)
			}
			policy := NetworkPolicy{Blocked: localPrefixes, Allowed: config.Localnet}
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
				return runSandboxContainer(ctx, config, root, installation, workload, policy)
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(config.sandboxHome().Join(".qwen/tmp/session-probe").String()); err != nil {
				t.Fatalf("private session data did not persist: %v", err)
			}
			if data, err := os.ReadFile(config.sandboxHome().Join("shared-home-probe").String()); err != nil || string(data) != "cached" {
				t.Fatalf("home writes did not persist: %q, %v", data, err)
			}
			podman := tools.Podman{Executable: config.Tools.Podman, RuntimeDirectory: root.Join("podman")}
			containers, err := podman.Run(ctx, strings.NewReader(""), "ps", "--all", "--quiet")
			if err != nil || containers != "" {
				t.Fatalf("expected the sandbox's private store to have no containers, got %q, %v", containers, err)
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
	if err := verifyCapabilities(); err != nil {
		t.Fatal(err)
	}
	if err := probeNSCreation(t.Context()); err != nil {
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
	installationProbe := tools.QwenInstallPath.Join("installation-probe")
	if data, err := os.ReadFile(installationProbe.String()); err != nil || string(data) != "installation" {
		t.Fatalf("Qwen installation is missing: %q, %v", data, err)
	}
	if err := os.WriteFile(installationProbe.String(), []byte("changed"), 0o600); !errors.Is(err, unix.EROFS) {
		t.Fatalf("Qwen installation must be read-only: %v", err)
	}
	project, err := utils.NewAbsPath(os.Getenv("POMPON_TEST_PROJECT"))
	if err != nil {
		t.Fatal(err)
	}
	home, err := utils.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Statfs(project.Join(".git").String(), &filesystem); err != nil {
		t.Fatal(err)
	}
	if filesystem.Flags&unix.ST_RDONLY == 0 {
		t.Fatal("repository metadata is writable")
	}
	if err := os.WriteFile(project.Join(".git/sandbox-write-probe").String(), []byte("probe"), 0o600); !errors.Is(err, unix.EROFS) {
		t.Fatalf("writing repository metadata must fail with EROFS: %v", err)
	}
	cwd, err := utils.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if cwd.String() != os.Getenv("POMPON_TEST_CWD") {
		t.Fatalf("sandbox working directory %q differs from host %q", cwd, os.Getenv("POMPON_TEST_CWD"))
	}
	for _, directory := range []utils.AbsPath{cwd, home, home.Join(".qwen")} {
		if err := probeWritableDirectory(directory); err != nil {
			t.Fatal(err)
		}
	}
	settings := home.Join(".qwen/settings.json")
	if data, err := os.ReadFile(settings.String()); err != nil || string(data) != "host data" {
		t.Fatalf("host Qwen settings are not shared: %q, %v", data, err)
	}
	if err := os.WriteFile(settings.String(), []byte("changed"), 0o600); !errors.Is(err, unix.EROFS) {
		t.Fatalf("Qwen settings must be read-only: %v", err)
	}
	qwen := home.Join(".qwen")
	if err := os.WriteFile(qwen.Join(".env").String(), []byte("changed"), 0o600); !errors.Is(err, unix.EROFS) {
		t.Fatalf("Qwen environment must be read-only: %v", err)
	}
	if _, err := os.Stat(qwen.Join("manual-session").String()); !os.IsNotExist(err) {
		t.Fatalf("manual Qwen session exposed: %v", err)
	}
	if _, err := qwen.Join("tmp").MkdirAll(0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(qwen.Join("tmp/session-probe").String(), []byte("session"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(home.Join("host-secret").String()); !os.IsNotExist(err) {
		t.Fatalf("unrelated host home file exposed: %v", err)
	}
	if _, err := os.Stat(home.Join(".cache/manual-cache").String()); !os.IsNotExist(err) {
		t.Fatalf("manual host cache exposed: %v", err)
	}
	if err := os.WriteFile(home.Join("shared-home-probe").String(), []byte("cached"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(os.Getenv("POMPON_TEST_CANARY")); !os.IsNotExist(err) {
		t.Fatal("host-only path was exposed", err)
	}
	client := http.Client{Timeout: 3 * time.Second}
	model := netip.MustParseAddrPort(os.Getenv("POMPON_TEST_MODEL"))
	endpoint := tcp.HostPort{Hostname: integrationModelHost, Port: model.Port()}
	response, err := client.Get("http://" + endpoint.String())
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
	if err := probeEgress(t.Context(), []netip.AddrPort{denied}, []netip.AddrPort{model}); err != nil {
		t.Fatal(err)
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
