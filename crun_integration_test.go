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
	"strings"
	"testing"
	"time"

	"github.com/pompon0/pompon0-qwen/firewall"
	"github.com/pompon0/pompon0-qwen/host"
	"github.com/pompon0/pompon0-qwen/sandbox"
	"github.com/pompon0/pompon0-qwen/tools"
	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/ns"
	"github.com/pompon0/pompon0-qwen/utils/scope"
	"github.com/pompon0/pompon0-qwen/utils/tcp"
	"golang.org/x/sys/unix"
)

func TestMain(m *testing.M) {
	// The launcher re-executes the test binary for sandbox supervision and container init.
	// Use the production entry point before Go's test flag parser runs.
	if len(os.Args) > 1 && os.Args[1] == internalCommand {
		main()
		return
	}
	os.Exit(m.Run())
}

const integrationModelHost tcp.Host = "model.sandbox.test"

func TestCrunIntegration(t *testing.T) {
	if os.Getenv("POMPON_CRUN_INTEGRATION") != "1" {
		t.Skip("set POMPON_CRUN_INTEGRATION=1 to test a live rootless crun sandbox")
	}
	user, ready := inSandboxSupervisor(t)
	if !ready {
		return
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
			installation := directory.Join("qwen")
			home := directory.Join("home")
			project := home.Join("project")
			wd := project.Join("nested")
			for _, path := range []utils.AbsPath{project.Join(".git"), wd, home.Join(".qwen"), home.Join(".cache"), installation} {
				if _, err := path.MkdirAll(0o700); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("HOME", home.String())
			t.Chdir(wd.String())
			hostConfig, err := host.DiscoverConfig()
			if err != nil {
				t.Fatal(err)
			}
			initMount, err := containerInitMount()
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{".qwen/settings.json", ".qwen/.env", ".qwen/manual-session", "host-secret", ".cache/manual-cache"} {
				if err := os.WriteFile(hostConfig.Home().Join(name).String(), []byte("host data"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(installation.Join("installation-probe").String(), []byte("installation"), 0o600); err != nil {
				t.Fatal(err)
			}
			canary, err := writeHostCanary(directory)
			if err != nil {
				t.Fatal(err)
			}
			invocation, err := parseArgs([]string{"--localnet=" + modelAddress.String(), "health-check"})
			if err != nil {
				t.Fatal(err)
			}
			allowed, hosts, err := invocation.Localnet.Resolve(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			hosts[integrationModelHost] = []netip.Addr{bind}
			// Overlapping IPv4 and IPv6 ranges must remain valid policy inputs.
			blocked := append(slices.Clone(firewall.LocalPrefixes), netip.PrefixFrom(bind, bind.BitLen()),
				netip.MustParsePrefix("10.0.0.0/9"), netip.MustParsePrefix("fd00::/8"))
			cmd := []string{
				"/usr/bin/env",
				"POMPON_CRUN_PROBE=1",
				"POMPON_TEST_UID=" + fmt.Sprint(user.UID),
				"POMPON_TEST_GID=" + fmt.Sprint(user.GID),
				"POMPON_TEST_PROJECT=" + hostConfig.Project().String(),
				"POMPON_TEST_CWD=" + hostConfig.WD().String(),
				"POMPON_TEST_MODEL=" + modelAddress.String(),
				"POMPON_TEST_DENIED=" + deniedAddress.String(),
				"POMPON_TEST_CANARY=" + canary.String(),
				sandboxLauncherPath.String(), "-test.run=^TestCrunProbe$", "-test.v",
			}
			input, err := openInternalRequest(cmdInternal{Container: utils.Some(cmdContainer{Workload: utils.Some(mapSlice(cmd, func(arg string) commandArg { return commandArg(arg) })), PrepareQwen: true})})
			if err != nil {
				t.Fatal(err)
			}
			defer input.Close()
			mounts, err := workspaceMounts(hostConfig, map[utils.AbsPath]tools.Mount{
				qwenInstallPath:     {Host: utils.Some(installation)},
				sandboxLauncherPath: initMount,
			})
			if err != nil {
				t.Fatal(err)
			}
			config := &sandbox.Config{
				Home:             hostConfig.Home(),
				WorkingDirectory: hostConfig.WD(),
				HostTools:        hostConfig.Tools(),
				User:             user,
				Firewall: firewall.Firewall{
					Blocked:        blocked,
					Allowed:        allowed,
					PingGroupRange: utils.Some(firewall.PingGroupRange{Low: 0, High: 0}),
				},
				EtcHosts:    hosts,
				ExtraMounts: mounts,
				ExtraFiles:  []*os.File{input},
			}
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
				stdio := utils.Some(tools.Stdio{Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr})
				return config.Run(ctx, containerInitCommand(), stdio)
			}); err != nil {
				t.Fatal(err)
			}
			sandboxHome := mounts[config.Home].Host.OrPanic("missing sandbox home host path")
			for _, name := range []string{"settings.json", ".env"} {
				if data, err := os.ReadFile(sandboxHome.Join(".qwen").Join(name).String()); err != nil || string(data) != "sandbox data" {
					t.Fatalf("Qwen configuration %s did not persist: %q, %v", name, data, err)
				}
				if data, err := os.ReadFile(home.Join(".qwen").Join(name).String()); err != nil || string(data) != "host data" {
					t.Fatalf("host Qwen configuration %s changed: %q, %v", name, data, err)
				}
			}
			if _, err := os.Stat(sandboxHome.Join(".qwen/tmp/session-probe").String()); err != nil {
				t.Fatalf("private session data did not persist: %v", err)
			}
			if data, err := os.ReadFile(sandboxHome.Join("shared-home-probe").String()); err != nil || string(data) != "cached" {
				t.Fatalf("home writes did not persist: %q, %v", data, err)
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

func TestCrunProbe(t *testing.T) {
	if os.Getenv("POMPON_CRUN_PROBE") != "1" {
		t.Skip("only executed inside the integration sandbox")
	}
	user := ns.GetUser()
	if fmt.Sprint(user.UID) != os.Getenv("POMPON_TEST_UID") || fmt.Sprint(user.GID) != os.Getenv("POMPON_TEST_GID") {
		t.Fatalf("sandbox did not preserve the caller's UID:GID, got %d:%d", user.UID, user.GID)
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
	installationProbe := qwenInstallPath.Join("installation-probe")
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
	qwen := home.Join(".qwen")
	for _, name := range []string{"settings.json", ".env"} {
		path := qwen.Join(name)
		if _, err := os.Stat(path.String()); !os.IsNotExist(err) {
			t.Fatalf("host Qwen configuration %s exposed: %v", name, err)
		}
		if err := os.WriteFile(path.String(), []byte("sandbox data"), 0o600); err != nil {
			t.Fatal(err)
		}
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
