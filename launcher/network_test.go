package launcher

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pompon0/pompon0-qwen/utils/tcp"
)

func TestNetHostnameResolution(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	// Use the system's localhost records, which can include IPv4, IPv6, or both.
	addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip", "localhost")
	if err != nil {
		t.Fatal(err)
	}
	for i, address := range addresses {
		addresses[i] = address.Unmap()
	}
	slices.SortFunc(addresses, netip.Addr.Compare)
	addresses = slices.Compact(addresses)
	if len(addresses) == 0 {
		t.Fatal("localhost resolved to no addresses")
	}

	duplicate := netip.AddrPortFrom(addresses[0], 8000)
	// Use the IPv4-mapped representation when the duplicate is IPv4.
	literal := netip.AddrFrom16(duplicate.Addr().As16())
	resolved, hosts, err := resolveEndpoints(ctx, []tcp.HostPort{
		{Hostname: "localhost", Port: 8000},
		{Hostname: "localhost", Port: 9000},
		{Hostname: tcp.Host(literal.String()), Port: duplicate.Port()},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(hosts["localhost"], addresses) {
		t.Fatalf("hosts entries = %v, want localhost at %v", hosts, addresses)
	}
	if !slices.Equal(hosts[tcp.Host(duplicate.Addr().String())], []netip.Addr{duplicate.Addr()}) || len(hosts) != 2 {
		t.Fatalf("hosts entries = %v, want the literal %s as well", hosts, duplicate.Addr())
	}
	var want []netip.AddrPort
	for _, address := range addresses {
		want = append(want, netip.AddrPortFrom(address, 8000), netip.AddrPortFrom(address, 9000))
	}
	if !slices.Equal(resolved, want) {
		t.Fatalf("resolved endpoints = %v, want %v", resolved, want)
	}
}

func TestNetResolutionFailureDiscardsWhitelist(t *testing.T) {
	for _, test := range []struct {
		name     string
		hostname tcp.Host
	}{
		{name: "overlong DNS label", hostname: tcp.Host(strings.Repeat("z", 64) + ".invalid.")},
		{name: "newline in hostname", hostname: "z\ninvalid.test"},
	} {
		t.Run(test.name, func(t *testing.T) {
			endpoints := []tcp.HostPort{
				{Hostname: "localhost", Port: 8000},
				{Hostname: test.hostname, Port: 9000},
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			resolved, hosts, err := resolveEndpoints(ctx, endpoints)
			if err == nil || errors.Is(err, context.DeadlineExceeded) || len(resolved) != 0 || len(hosts) != 0 {
				t.Fatalf("invalid hostname must fail resolution without partial results: %v, %v, %v", resolved, hosts, err)
			}
		})
	}
}
