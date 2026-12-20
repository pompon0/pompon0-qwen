package main

import (
	"cmp"
	"context"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strings"

	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/tcp"
)

const npmRegistryHost = "registry.npmjs.org"

type hostEntries map[string][]netip.Addr

// resolve accepts literal addresses and caches DNS results for the sandbox hosts file.
func (hosts hostEntries) resolve(ctx context.Context, resolver *net.Resolver, host string) ([]netip.Addr, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if address, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{address.Unmap()}, nil
	}
	host = strings.ToLower(host)
	if addresses, found := utils.MapAt(hosts, host).Get(); found {
		return addresses, nil
	}
	if host == "" || strings.ContainsAny(host, " \t\r\n\v\f#") {
		return nil, fmt.Errorf("invalid hostname %q", host)
	}
	addresses, err := resolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, fmt.Errorf("LookupNetIP(%s): %w", host, err)
	}
	if len(addresses) == 0 {
		return nil, fmt.Errorf("hostname %q resolved to no addresses", host)
	}
	for i, address := range addresses {
		addresses[i] = address.Unmap()
	}
	slices.SortFunc(addresses, netip.Addr.Compare)
	addresses = slices.Compact(addresses)
	hosts[host] = addresses
	return addresses, nil
}

// resolveWorkload seeds the hosts file with npm and Qwen provider endpoints.
func (hosts hostEntries) resolveWorkload(ctx context.Context, baseURL string) error {
	if _, err := hosts.resolve(ctx, net.DefaultResolver, npmRegistryHost); err != nil {
		return err
	}
	if endpoint, err := url.Parse(baseURL); err == nil && endpoint.Hostname() != "" {
		if _, err := hosts.resolve(ctx, net.DefaultResolver, endpoint.Hostname()); err != nil {
			return err
		}
	}
	// These defaults are optional for users of other providers.
	for _, host := range []string{"api.openai.com", "auth.qwen.ai", "chat.qwen.ai"} {
		_, _ = hosts.resolve(ctx, net.DefaultResolver, host)
	}
	return ctx.Err()
}

// Localnet lists explicitly allowed TCP/UDP host:port destinations.
// Qwen settings cannot add entries.
type Localnet []tcp.HostPort

// Set parses, normalizes, and deduplicates the endpoints passed to --localnet.
func (localnet *Localnet) Set(value string) error {
	var endpoints Localnet
	if value != "" {
		for entry := range strings.SplitSeq(value, ",") {
			endpoint, err := tcp.ParseHostPort(strings.TrimSpace(entry))
			if err != nil {
				return fmt.Errorf("parse localnet endpoint %q: %w", entry, err)
			}
			if address, err := netip.ParseAddr(endpoint.Hostname); err == nil {
				if address.Zone() != "" {
					return fmt.Errorf("localnet endpoint %q must not contain an IPv6 zone", entry)
				}
				endpoint.Hostname = address.Unmap().String()
			} else {
				endpoint.Hostname = strings.ToLower(endpoint.Hostname)
			}
			endpoints = append(endpoints, endpoint)
		}
	}
	slices.SortFunc(endpoints, func(a, b tcp.HostPort) int {
		if comparison := strings.Compare(a.Hostname, b.Hostname); comparison != 0 {
			return comparison
		}
		return cmp.Compare(a.Port, b.Port)
	})
	*localnet = slices.Compact(endpoints)
	return nil
}

func (localnet Localnet) String() string {
	entries := make([]string, len(localnet))
	for i, endpoint := range localnet {
		entries[i] = endpoint.String()
	}
	return strings.Join(entries, ",")
}

func (Localnet) Type() string { return "host:port,..." }

// Resolve expands the configured exceptions into IP address and port pairs.
func (localnet Localnet) Resolve(ctx context.Context) ([]netip.AddrPort, error) {
	return localnet.resolve(ctx, net.DefaultResolver, make(hostEntries))
}

// resolve shares DNS results between the firewall exceptions and the sandbox hosts file.
func (localnet Localnet) resolve(ctx context.Context, resolver *net.Resolver, hosts hostEntries) ([]netip.AddrPort, error) {
	var result []netip.AddrPort
	for _, endpoint := range localnet {
		addresses, err := hosts.resolve(ctx, resolver, endpoint.Hostname)
		if err != nil {
			return nil, err
		}
		for _, address := range addresses {
			result = append(result, netip.AddrPortFrom(address, endpoint.Port))
		}
	}
	slices.SortFunc(result, netip.AddrPort.Compare)
	result = slices.Compact(result)
	return result, nil
}
