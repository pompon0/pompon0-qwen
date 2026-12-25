package tools

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"slices"

	"github.com/pompon0/pompon0-qwen/utils/ns"
)

// probePastaTAPConfig checks the TAP and its expected IP configuration.
func (p *Pasta) probePastaTAPConfig(ctx context.Context) error {
	link, err := p.networkNamespace.Interface(ctx, pastaTAP)
	if err != nil {
		return err
	}
	if link.Flags&net.FlagUp == 0 {
		return fmt.Errorf("pasta TAP %s is down", pastaTAP)
	}
	addresses := slices.DeleteFunc(link.Addresses, func(address netip.Prefix) bool {
		return address.Addr().IsLinkLocalUnicast()
	})
	routes := link.DefaultRoutes
	if len(addresses) == 0 && len(routes) == 0 {
		return fmt.Errorf("pasta TAP %s has no configured IPv4 or IPv6 addresses and routes", pastaTAP)
	}
	for _, network := range pastaNetworks {
		hasAddress := slices.ContainsFunc(addresses, func(address netip.Prefix) bool {
			return address.Addr().Is4() == network.address.Addr().Is4()
		})
		ipv6 := network.address.Addr().Is6()
		hasDefault := slices.ContainsFunc(routes, func(route ns.DefaultRoute) bool { return route.IPv6 == ipv6 })
		// pasta can omit a family unavailable on the host. A link-local IPv6
		// address alone does not mean that pasta configured IPv6.
		if !hasAddress && !hasDefault {
			continue
		}
		if !slices.Contains(addresses, network.address) {
			return fmt.Errorf("pasta TAP %s is missing address %s", pastaTAP, network.address)
		}
		if !slices.Contains(routes, ns.DefaultRoute{IPv6: ipv6, Link: link.Index, Gateway: network.gateway}) {
			return fmt.Errorf("pasta TAP %s is missing a default route via %s", pastaTAP, network.gateway)
		}
	}
	return ctx.Err()
}
