package tcp

import (
	"context"
	"fmt"
	"math"
	"net/netip"
	"strings"
	"testing"

	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/require"
	"github.com/pompon0/pompon0-qwen/utils/scope"
)

func TestTestReservePort(t *testing.T) {
	for _, ip := range utils.Slice(
		IPv4Loopback(),
		netip.IPv4Unspecified(),
		netip.IPv6Loopback(),
		netip.IPv6Unspecified(),
	) {
		t.Run(ip.String(), func(t *testing.T) {
			addr := TestReservePort(ip)
			for i := range 5 {
				t.Logf("iteration %v - reserved port should be reopenable", i)
				err := scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
					t.Logf("open listener on %v", addr)
					l, err := Listen(addr)
					if err != nil {
						return fmt.Errorf("Listen(): %v", err)
					}
					t.Log("try to open duplicate listener (should fail)")
					if _, err = Listen(addr); err != nil {
						t.Logf("opening duplicate listener failed with: %v", err)
					} else {
						l.Close()
						return fmt.Errorf("duplicate listener created, while it should error")
					}
					t.Log("spawn task accepting connections")
					s.SpawnBg(func() error {
						for {
							conn, err := l.AcceptOrClose(ctx)
							if err != nil {
								return utils.IgnoreCancel(err)
							}
							defer conn.Close()
						}
					})
					t.Log("dial a bunch of connections")
					for range 3 {
						conn, err := Dial(ctx, addr)
						if err != nil {
							return fmt.Errorf("Dial(): %w", err)
						}
						defer conn.Close()
					}
					t.Log("connections established")
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestHostPortValidation(t *testing.T) {
	label := strings.Repeat("h", 63)
	maxHostname := strings.Join([]string{label, label, label, label[:61]}, ".")
	for _, tc := range []struct {
		name  string
		addr  HostPort
		valid bool
	}{
		{"hostname", HostPort{Hostname: "example.com", Port: 26656}, true},
		{"ipv6", HostPort{Hostname: "::1", Port: 1}, true},
		{"ipv6 zone", HostPort{Hostname: "fe80::1%eth0", Port: 1}, false},
		{"maximum values", HostPort{Hostname: Host(maxHostname), Port: math.MaxUint16}, true},
		{"empty hostname", HostPort{Port: 26656}, false},
		{"comma in hostname", HostPort{Hostname: "public,example.com", Port: 26656}, false},
		{"empty DNS label", HostPort{Hostname: "a..example.com", Port: 26656}, false},
		{"leading hyphen", HostPort{Hostname: "-a.example.com", Port: 26656}, false},
		{"hyphen within a label", HostPort{Hostname: "a-b.example.com", Port: 26656}, true},
		{"long DNS label", HostPort{Hostname: Host(label + "h.example.com"), Port: 26656}, false},
		{"long hostname", HostPort{Hostname: Host(maxHostname + "h"), Port: 26656}, false},
		{"hostname byte limit", HostPort{Hostname: Host(strings.Repeat("é", MaxHostnameLen/2+1)), Port: 26656}, false},
		{"zero port", HostPort{Hostname: "example.com"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.addr.Verify()
			if tc.valid {
				require.NoError(t, err)
				parsed, err := ParseHostPort(tc.addr.String())
				require.NoError(t, err)
				require.Equal(t, tc.addr, parsed)
			} else {
				require.Error(t, err)
				_, err := ParseHostPort(tc.addr.String())
				require.Error(t, err)
				_, err = tc.addr.Resolve(t.Context())
				require.Error(t, err)
			}
		})
	}
}

func TestParseHostPortLowercasesHostname(t *testing.T) {
	parsed, err := ParseHostPort("EXample.COM.:443")
	require.NoError(t, err)
	require.Equal(t, HostPort{Hostname: "example.com.", Port: 443}, parsed)
}

func TestHostPortResolve(t *testing.T) {
	for _, addr := range []netip.AddrPort{
		netip.AddrPortFrom(IPv4Loopback(), 26656),
		netip.MustParseAddrPort("[::ffff:127.0.0.1]:26656"),
		netip.AddrPortFrom(netip.IPv6Loopback(), 26656),
	} {
		t.Run(addr.String(), func(t *testing.T) {
			hp := HostPort{Hostname: Host(addr.Addr().String()), Port: addr.Port()}
			resolved, err := hp.Resolve(t.Context())
			require.NoError(t, err)
			require.Equal(t, 1, len(resolved))
			require.Equal(t, addr.Addr().Unmap(), resolved[0].Addr())
			require.Equal(t, addr.Port(), resolved[0].Port())
		})
	}
}
