package main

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

func TestPolicyUsesFixedNonPublicRanges(t *testing.T) {
	policy := NetworkPolicy{Blocked: localPrefixes}
	for _, value := range []string{"10.0.0.1", "127.0.0.1", "192.168.1.1", "100.64.0.1", "169.254.169.254", "198.18.0.1", "224.0.0.1", "::", "::1", "fc00::1", "fe80::1", "ff02::1", "2001:db8::1"} {
		if !policyBlocks(policy, netip.MustParseAddr(value)) {
			t.Errorf("policy does not block %s", value)
		}
	}
	for _, address := range []string{"1.1.1.1", "2606:4700:4700::1111", "64:ff9b::101:101", "2001:4860::8889", "12.3.4.5", "2606:4700:1234::1", "11.2.3.4", "9.8.7.6", "2001:4860:abcd::1", "2001:4860::8888", "64:ff9b::908:706"} {
		if policyBlocks(policy, netip.MustParseAddr(address)) {
			t.Fatalf("public internet blocked: %s", address)
		}
	}
}

func policyBlocks(policy NetworkPolicy, address netip.Addr) bool {
	for _, prefix := range policy.Blocked {
		if prefix.Contains(address) {
			return true
		}
	}
	return false
}

func TestLocalnetHostnameResolution(t *testing.T) {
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

	var localnet Localnet
	duplicate := netip.AddrPortFrom(addresses[0], 8000)
	if err := localnet.Set("LocalHost:8000,LOCALHOST:9000," + duplicate.String()); err != nil {
		t.Fatal(err)
	}
	resolved, hosts, err := localnet.Resolve(ctx)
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

func TestLocalnetResolutionFailureDiscardsWhitelist(t *testing.T) {
	for _, test := range []struct {
		name     string
		hostname tcp.Host
	}{
		{name: "overlong DNS label", hostname: tcp.Host(strings.Repeat("z", 64) + ".invalid.")},
		{name: "newline in hostname", hostname: "z\ninvalid.test"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var localnet Localnet
			endpoint := tcp.HostPort{Hostname: test.hostname, Port: 9000}
			if err := localnet.Set("localhost:8000," + endpoint.String()); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			resolved, hosts, err := localnet.Resolve(ctx)
			if err == nil || errors.Is(err, context.DeadlineExceeded) || len(resolved) != 0 || len(hosts) != 0 {
				t.Fatalf("invalid hostname must fail resolution without partial results: %v, %v, %v", resolved, hosts, err)
			}
		})
	}
}
