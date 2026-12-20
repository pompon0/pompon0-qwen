package main

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/pompon0/pompon0-qwen/utils/tcp"
)

// Localnet lists explicitly allowed TCP/UDP host:port destinations.
// Qwen settings cannot add entries.
type Localnet []tcp.HostPort

// Set parses, normalizes, and deduplicates the endpoints passed to --localnet.
func (localnet *Localnet) Set(value string) error {
	var res Localnet
	if value != "" {
		for entry := range strings.SplitSeq(value, ",") {
			hp, err := tcp.ParseHostPort(strings.TrimSpace(entry))
			if err != nil {
				return fmt.Errorf("parse localnet endpoint %q: %w", entry, err)
			}
			res = append(res,hp)
		}
	}
	*localnet = res 
	return nil
}

func (localnet Localnet) String() string {
	entries := make([]string, len(localnet))
	for i, hp := range localnet {
		entries[i] = hp.String()
	}
	return strings.Join(entries, ",")
}

func (Localnet) Type() string { return "host:port,..." }

func dedupFunc[T comparable](s []T, cmp func(a,b T) int) []T {
	s = slices.Clone(s)
	slices.SortFunc(s,cmp)
	return slices.Compact(s)
}

// Resolve computes
// * whitelisted addresses that container may connect to
// * dns entries that container may lookup
func (localnet Localnet) Resolve(ctx context.Context) ([]netip.AddrPort, map[string][]netip.Addr, error) {
	var whitelist []netip.AddrPort
	dns := map[string][]netip.Addr{}
	for _, hp := range localnet {
		addrPorts, err := hp.Resolve(ctx) 
		if err != nil {
			return nil, nil, err
		}
		var addrs []netip.Addr
		for _,addrPort := range addrPorts {
			addrs = append(addrs,addrPort.Addr())
		}
		whitelist = append(whitelist,addrPorts...)
		dns[hp.Hostname] = append(dns[hp.Hostname],addrs...)
	}
	whitelist = dedupFunc(whitelist,netip.AddrPort.Compare)
	for h, addrs := range dns {
		dns[h] = dedupFunc(addrs, netip.Addr.Compare)
	}
	return whitelist,dns,nil 
}
