package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"runtime"
	"strconv"

	"github.com/google/nftables"
	"github.com/google/nftables/binaryutil"
	"github.com/google/nftables/expr"
	"github.com/pompon0/pompon0-qwen/utils"
	"golang.org/x/net/ipv6"
	"golang.org/x/sys/unix"
)

// Firewall describes the destinations permitted by the supervisor.
type Firewall struct {
	Blocked []netip.Prefix
	Allowed []netip.AddrPort // Explicit destination exceptions to Blocked.
}

// localPrefixes contains fixed local and special-use ranges. Publicly routable host and LAN addresses are treated
// like other public destinations, without inspecting host interfaces or routes.
// This list is read-only.
var localPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/96"),
	netip.MustParsePrefix("::ffff:0:0/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("100:0:0:1::/64"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"),
	netip.MustParsePrefix("5f00::/16"),
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("fec0::/10"),
	netip.MustParsePrefix("ff00::/8"),
}

type containerPID int

// parseContainerPID accepts a positive decimal PID that fits in a signed 32-bit integer.
func parseContainerPID(s string) (containerPID, error) {
	pid, err := strconv.ParseUint(s, 10, 31)
	if err != nil || pid == 0 {
		return 0, fmt.Errorf("invalid container PID %q", s)
	}
	return containerPID(pid), nil
}

// InstallFirewall validates and applies the egress policy before the workload starts.
// It runs only in the short-lived setup process and leaves the calling thread
// locked after setns so Go cannot reuse it for other work.
func (pid containerPID) InstallFirewall(policy Firewall) error {
	for _, prefix := range policy.Blocked {
		if !prefix.IsValid() || prefix.Addr().Zone() != "" {
			return fmt.Errorf("invalid blocked prefix %s", prefix)
		}
	}
	for _, ap := range policy.Allowed {
		if !ap.IsValid() || ap.Port() == 0 || ap.Addr().Zone() != "" {
			return fmt.Errorf("invalid allowed endpoint %s", ap)
		}
	}

	const proc utils.AbsPath = "/proc"
	target, err := os.Open(proc.Join(fmt.Sprintf("%d/ns/net", pid)).String())
	if err != nil {
		return fmt.Errorf("open container network namespace: %w", err)
	}
	defer target.Close()

	runtime.LockOSThread()
	currentInfo, err := os.Stat(proc.Join("thread-self/ns/net").String())
	if err != nil {
		runtime.UnlockOSThread()
		return fmt.Errorf("stat current network namespace: %w", err)
	}
	targetInfo, err := target.Stat()
	if err != nil {
		runtime.UnlockOSThread()
		return fmt.Errorf("stat container network namespace: %w", err)
	}
	if os.SameFile(currentInfo, targetInfo) {
		runtime.UnlockOSThread()
		return errors.New("container shares the current network namespace")
	}
	if err := unix.Setns(int(target.Fd()), unix.CLONE_NEWNET); err != nil {
		runtime.UnlockOSThread()
		return fmt.Errorf("join container network namespace: %w", err)
	}
	connection, err := nftables.New()
	if err != nil {
		return fmt.Errorf("nftables.New(): %w", err)
	}
	table := connection.AddTable(&nftables.Table{Name: "qwen_egress", Family: nftables.TableFamilyINet})
	for _, chain := range []struct {
		name  string
		hook  nftables.ChainHook
		rules [][]expr.Any
	}{
		{"output", *nftables.ChainHookOutput, policy.outputRules()},
		{"input", *nftables.ChainHookInput, inputRules()},
		{"forward", *nftables.ChainHookForward, nil},
	} {
		drop := nftables.ChainPolicyDrop
		installed := connection.AddChain(&nftables.Chain{
			Name: chain.name, Table: table, Type: nftables.ChainTypeFilter,
			Hooknum: &chain.hook, Priority: nftables.ChainPriorityFilter, Policy: &drop,
		})
		for _, expressions := range chain.rules {
			connection.AddRule(&nftables.Rule{Table: table, Chain: installed, Exprs: expressions})
		}
	}
	// Commit the complete policy atomically. The short-lived connection opened
	// by Flush is closed by the library before it returns.
	if err := connection.Flush(); err != nil {
		return fmt.Errorf("nftables.Flush(): %w", err)
	}
	return nil
}

// readFirewall reads the supervisor's policy.
func readFirewall(input io.Reader) (Firewall, error) {
	var policy Firewall
	decoder := json.NewDecoder(input)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&policy); err != nil {
		return Firewall{}, fmt.Errorf("decode firewall policy: %w", err)
	}
	return policy, nil
}

// outputRules allows local exceptions before rejecting blocked destination ranges.
func (policy Firewall) outputRules() [][]expr.Any {
	// Traffic routed to lo stays in the namespace, including nftables
	// reject replies addressed to the sandbox's own interface addresses.
	rules := [][]expr.Any{accept(metaEquals(expr.MetaKeyOIFNAME, []byte("lo\x00"))...)}
	// IPv6 needs outbound neighbor discovery and router solicitation.
	// These control messages do not grant TCP/UDP access to blocked destinations.
	for _, kind := range []ipv6.ICMPType{ipv6.ICMPTypeRouterSolicitation, ipv6.ICMPTypeNeighborSolicitation, ipv6.ICMPTypeNeighborAdvertisement} {
		rules = append(rules, icmpv6Rule(kind, true))
	}
	for _, endpoint := range policy.Allowed {
		for _, protocol := range []byte{unix.IPPROTO_TCP, unix.IPPROTO_UDP} {
			expressions := destinationMatches(netip.PrefixFrom(endpoint.Addr(), endpoint.Addr().BitLen()))
			expressions = append(expressions, metaEquals(expr.MetaKeyL4PROTO, []byte{protocol})...)
			expressions = append(expressions, payloadEquals(expr.PayloadBaseTransportHeader, 2, binaryutil.BigEndian.PutUint16(endpoint.Port()))...)
			rules = append(rules, accept(expressions...))
		}
	}
	// Separate prefix rules accept overlaps without userspace interval merging.
	for _, prefix := range policy.Blocked {
		rules = append(rules, rejectDestination(prefix))
		if prefix.Addr().Is4() {
			// The well-known NAT64 prefix embeds IPv4 in its final 32 bits. Apply the
			// same blocks there so IPv6 translation cannot bypass IPv4 restrictions.
			address := netip.MustParseAddr("64:ff9b::").As16()
			ipv4 := prefix.Addr().As4()
			copy(address[12:], ipv4[:])
			rules = append(rules, rejectDestination(netip.PrefixFrom(netip.AddrFrom16(address), 96+prefix.Bits())))
		}
	}
	for _, family := range []byte{unix.NFPROTO_IPV4, unix.NFPROTO_IPV6} {
		rules = append(rules, accept(metaEquals(expr.MetaKeyNFPROTO, []byte{family})...))
	}
	return rules
}

// rejectDestination rejects packets matching the destination prefix.
func rejectDestination(prefix netip.Prefix) []expr.Any {
	return append(destinationMatches(prefix), &expr.Reject{Type: unix.NFT_REJECT_ICMPX_UNREACH, Code: unix.NFT_REJECT_ICMPX_ADMIN_PROHIBITED})
}

// inputRules follows the official nftables dual-stack workstation example:
// https://wiki.nftables.org/wiki-nftables/index.php/Simple_ruleset_for_a_workstation#fw.inet.basic
//
// With the default drop policy installed by Install, it permits:
//   - Loopback traffic between processes inside the sandbox.
//   - Packets belonging to established connections or related flows, so replies
//     and connection-related ICMP errors can return.
//   - IPv6 router advertisements, neighbor solicitations, and neighbor advertisements,
//     which are needed for IPv6 connectivity before connections are established.
//
// The input chain's default drop policy discards all other incoming traffic,
// including unsolicited TCP/UDP connections. Outbound restrictions are applied
// separately by outputRules; the reference example leaves outbound traffic unrestricted.
func inputRules() [][]expr.Any {
	rules := [][]expr.Any{
		accept(metaEquals(expr.MetaKeyIIFNAME, []byte("lo\x00"))...),
		{
			&expr.Ct{Key: expr.CtKeySTATE, Register: 1},
			&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 4,
				Mask: binaryutil.NativeEndian.PutUint32(expr.CtStateBitESTABLISHED | expr.CtStateBitRELATED), Xor: make([]byte, 4)},
			&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: make([]byte, 4)},
			&expr.Verdict{Kind: expr.VerdictAccept},
		},
	}
	for _, kind := range []ipv6.ICMPType{ipv6.ICMPTypeRouterAdvertisement, ipv6.ICMPTypeNeighborSolicitation, ipv6.ICMPTypeNeighborAdvertisement} {
		rules = append(rules, icmpv6Rule(kind, false))
	}
	return rules
}

// accept appends an accept verdict after the supplied match expressions.
func accept(expressions ...expr.Any) []expr.Any {
	return append(expressions, &expr.Verdict{Kind: expr.VerdictAccept})
}

// metaEquals matches an nftables packet metadata field against raw bytes.
func metaEquals(key expr.MetaKey, data []byte) []expr.Any {
	return []expr.Any{&expr.Meta{Key: key, Register: 1}, &expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: data}}
}

// payloadEquals matches packet bytes at an offset relative to the given header.
func payloadEquals(base expr.PayloadBase, offset uint32, data []byte) []expr.Any {
	return []expr.Any{
		&expr.Payload{DestRegister: 1, Base: base, Offset: offset, Len: uint32(len(data))},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: data},
	}
}

// destinationMatches matches the packet family and destination prefix.
func destinationMatches(prefix netip.Prefix) []expr.Any {
	address := prefix.Masked().Addr()
	family, offset := byte(unix.NFPROTO_IPV6), uint32(24)
	if address.Is4() {
		family, offset = unix.NFPROTO_IPV4, 16
	}
	data := address.AsSlice()
	expressions := metaEquals(expr.MetaKeyNFPROTO, []byte{family})
	expressions = append(expressions, &expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: offset, Len: uint32(len(data))})
	if prefix.Bits() != address.BitLen() {
		expressions = append(expressions, &expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: uint32(len(data)),
			Mask: net.CIDRMask(prefix.Bits(), address.BitLen()), Xor: make([]byte, len(data))})
	}
	return append(expressions, &expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: data})
}

// icmpv6Rule accepts the given ICMPv6 type and can require a hop limit of 255.
func icmpv6Rule(kind ipv6.ICMPType, requireLinkHopLimit bool) []expr.Any {
	expressions := metaEquals(expr.MetaKeyNFPROTO, []byte{unix.NFPROTO_IPV6})
	expressions = append(expressions, metaEquals(expr.MetaKeyL4PROTO, []byte{unix.IPPROTO_ICMPV6})...)
	if requireLinkHopLimit {
		expressions = append(expressions, payloadEquals(expr.PayloadBaseNetworkHeader, 7, []byte{255})...)
	}
	expressions = append(expressions, payloadEquals(expr.PayloadBaseTransportHeader, 0, []byte{byte(kind)})...)
	return accept(expressions...)
}
