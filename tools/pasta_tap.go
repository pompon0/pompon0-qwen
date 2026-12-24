package tools

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"os"
	"runtime"
	"slices"

	"github.com/mdlayher/netlink"
	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/scope"
	"golang.org/x/sys/unix"
)

// probePastaTAP checks the TAP from a dedicated thread in the sandbox network namespace.
func probePastaTAP(ctx context.Context, networkNamespace utils.AbsPath) error {
	namespace, err := os.Open(networkNamespace.String())
	if err != nil {
		return fmt.Errorf("Open(network namespace): %w", err)
	}
	defer namespace.Close()
	return scope.Run(ctx, func(ctx context.Context, _ scope.Scope) error {
		runtime.LockOSThread()
		if err := unix.Setns(int(namespace.Fd()), unix.CLONE_NEWNET); err != nil {
			runtime.UnlockOSThread()
			return fmt.Errorf("Setns(network namespace): %w", err)
		}
		// The Go runtime discards this thread when the scoped goroutine exits.
		// Joining the host network namespace again would require host capabilities.
		return probePastaTAPConfig(ctx)
	})
}

// probePastaTAPConfig checks the link and its local IP configuration.
func probePastaTAPConfig(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	link, err := net.InterfaceByName(pastaTAP)
	if err != nil {
		return fmt.Errorf("InterfaceByName(%s): %w", pastaTAP, err)
	}
	if link.Flags&net.FlagUp == 0 {
		return fmt.Errorf("pasta TAP %s is down", pastaTAP)
	}
	addrs, err := link.Addrs()
	if err != nil {
		return fmt.Errorf("Addrs(%s): %w", pastaTAP, err)
	}
	var addresses []netip.Prefix
	for _, addr := range addrs {
		prefix, err := netip.ParsePrefix(addr.String())
		if err != nil {
			return fmt.Errorf("ParsePrefix(%s): %w", addr, err)
		}
		if !prefix.Addr().IsLinkLocalUnicast() {
			addresses = append(addresses, prefix)
		}
	}
	routes, err := pastaDefaultRoutes(ctx)
	if err != nil {
		return err
	}
	if len(addresses) == 0 && len(routes) == 0 {
		return fmt.Errorf("pasta TAP %s has no configured IPv4 or IPv6 addresses and routes", pastaTAP)
	}
	for _, network := range pastaNetworks {
		hasAddress := slices.ContainsFunc(addresses, func(address netip.Prefix) bool {
			return address.Addr().Is4() == network.address.Addr().Is4()
		})
		family := uint8(unix.AF_INET6)
		if network.address.Addr().Is4() {
			family = unix.AF_INET
		}
		hasDefault := slices.ContainsFunc(routes, func(route pastaRoute) bool { return route.family == family })
		// pasta can omit a family unavailable on the host. A link-local IPv6
		// address alone does not mean that pasta configured IPv6.
		if !hasAddress && !hasDefault {
			continue
		}
		if !slices.Contains(addresses, network.address) {
			return fmt.Errorf("pasta TAP %s is missing address %s", pastaTAP, network.address)
		}
		if !slices.Contains(routes, pastaRoute{family: family, link: uint32(link.Index), gateway: network.gateway}) {
			return fmt.Errorf("pasta TAP %s is missing a default route via %s", pastaTAP, network.gateway)
		}
	}
	return ctx.Err()
}

type pastaRoute struct {
	family  uint8
	link    uint32
	gateway netip.Addr
}

// pastaDefaultRoutes reads the kernel's unicast default routes in the main routing table.
func pastaDefaultRoutes(ctx context.Context) ([]pastaRoute, error) {
	conn, err := netlink.Dial(unix.NETLINK_ROUTE, &netlink.Config{})
	if err != nil {
		return nil, fmt.Errorf("Dial(NETLINK_ROUTE): %w", err)
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return nil, fmt.Errorf("SetDeadline(pasta route lookup): %w", err)
		}
	}
	messages, err := conn.Execute(netlink.Message{
		Header: netlink.Header{Type: unix.RTM_GETROUTE, Flags: netlink.Request | netlink.Dump},
		Data:   make([]byte, unix.SizeofRtMsg),
	})
	if err != nil {
		return nil, fmt.Errorf("Execute(RTM_GETROUTE): %w", err)
	}
	var routes []pastaRoute
	for _, message := range messages {
		var header unix.RtMsg
		offset, err := binary.Decode(message.Data, binary.NativeEndian, &header)
		if err != nil {
			return nil, fmt.Errorf("Decode(RtMsg): %w", err)
		}
		if header.Dst_len != 0 || header.Type != unix.RTN_UNICAST ||
			(header.Family != unix.AF_INET && header.Family != unix.AF_INET6) {
			continue
		}
		attrs, err := netlink.NewAttributeDecoder(message.Data[offset:])
		if err != nil {
			return nil, fmt.Errorf("NewAttributeDecoder(default route): %w", err)
		}
		route := pastaRoute{family: header.Family}
		table := uint32(header.Table)
		for attrs.Next() {
			switch attrs.Type() {
			case unix.RTA_TABLE:
				table = attrs.Uint32()
			case unix.RTA_OIF:
				route.link = attrs.Uint32()
			case unix.RTA_GATEWAY:
				gateway, ok := netip.AddrFromSlice(attrs.Bytes())
				if !ok {
					return nil, fmt.Errorf("invalid gateway address in default route for family %d", route.family)
				}
				route.gateway = gateway
			}
		}
		if err := attrs.Err(); err != nil {
			return nil, fmt.Errorf("decode default route: %w", err)
		}
		if table == unix.RT_TABLE_MAIN {
			routes = append(routes, route)
		}
	}
	return routes, nil
}
