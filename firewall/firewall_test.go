package firewall

import (
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/nftables/expr"
	"github.com/pompon0/pompon0-qwen/utils/ns"
	"golang.org/x/sys/unix"
)

func TestInstallFirewallRejectsInvalidPolicyEntries(t *testing.T) {
	for _, test := range []struct {
		policy Firewall
		want   string
	}{
		{Firewall{Allowed: []netip.AddrPort{{}}}, "invalid allowed endpoint"},
		{Firewall{Allowed: []netip.AddrPort{netip.MustParseAddrPort("192.168.1.50:0")}}, "invalid allowed endpoint"},
		{Firewall{Allowed: []netip.AddrPort{netip.MustParseAddrPort("[fe80::1%eth0]:8000")}}, "invalid allowed endpoint"},
	} {
		if err := test.policy.Install(ns.NetNS{}); err == nil || !strings.HasPrefix(err.Error(), test.want) {
			t.Errorf("install(%+v) = %v, want %q", test.policy, err, test.want)
		}
	}
}

func TestFirewallAddressClasses(t *testing.T) {
	for _, test := range []struct {
		name            string
		public, private bool
	}{
		{name: "explicit endpoints only"},
		{name: "public", public: true},
		{name: "private", private: true},
		{name: "all", public: true, private: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			policy := Firewall{
				AllowedPublic:  test.public,
				AllowedPrivate: test.private,
				Allowed:        []netip.AddrPort{netip.MustParseAddrPort("192.168.1.50:443")},
			}
			rules := policy.outputRules()
			for _, rule := range rules[len(rules)-2:] {
				checkEgressVerdict(t, rule[len(rule)-1], test.public)
			}
			for _, value := range []string{"192.168.0.0/16", "fc00::/7", "64:ff9b::c0a8:0/112"} {
				prefix := netip.MustParsePrefix(value)
				match := destinationMatches(prefix)
				index := slices.IndexFunc(rules, func(rule []expr.Any) bool {
					return reflect.DeepEqual(rule[:len(rule)-1], match)
				})
				if test.public == test.private {
					if index != -1 {
						t.Errorf("redundant rule for %s", prefix)
					}
				} else if index == -1 {
					t.Errorf("missing rule for %s", prefix)
				} else {
					rule := rules[index]
					checkEgressVerdict(t, rule[len(rule)-1], test.private)
				}
			}
		})
	}
}

func checkEgressVerdict(t *testing.T, verdict expr.Any, allowed bool) {
	t.Helper()
	if allowed {
		if accept, ok := verdict.(*expr.Verdict); !ok || accept.Kind != expr.VerdictAccept {
			t.Errorf("egress verdict = %#v, want accept", verdict)
		}
	} else if rejected, ok := verdict.(*expr.Reject); !ok || rejected.Code != unix.NFT_REJECT_ICMPX_ADMIN_PROHIBITED {
		t.Errorf("egress verdict = %#v, want administrative prohibition", verdict)
	}
}

func TestFirewallUsesFixedNonPublicRanges(t *testing.T) {
	for _, value := range []string{"10.0.0.1", "127.0.0.1", "192.168.1.1", "100.64.0.1", "169.254.169.254", "198.18.0.1", "224.0.0.1", "::", "::1", "fc00::1", "fe80::1", "ff02::1", "2001:db8::1"} {
		if !isLocalAddress(netip.MustParseAddr(value)) {
			t.Errorf("private ranges do not include %s", value)
		}
	}
	for _, address := range []string{"1.1.1.1", "2606:4700:4700::1111", "64:ff9b::101:101", "2001:4860::8889", "12.3.4.5", "2606:4700:1234::1", "11.2.3.4", "9.8.7.6", "2001:4860:abcd::1", "2001:4860::8888", "64:ff9b::908:706"} {
		if isLocalAddress(netip.MustParseAddr(address)) {
			t.Fatalf("public address classified as private: %s", address)
		}
	}
}

func isLocalAddress(address netip.Addr) bool {
	return slices.ContainsFunc(LocalPrefixes, func(prefix netip.Prefix) bool { return prefix.Contains(address) })
}
