package main

import (
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/nftables/expr"
)

func TestReadSandboxLaunchRejectsInvalidJSON(t *testing.T) {
	for _, input := range []string{
		``,
		`{`,
		`{"Unknown":true}`,
		`{"Firewall":{"Blocked":["invalid"]}}`,
	} {
		if _, err := readSandboxLaunch(strings.NewReader(input)); err == nil {
			t.Fatalf("accepted invalid firewall input %q", input)
		}
	}
}

func TestInstallFirewallRejectsInvalidPolicyEntries(t *testing.T) {
	for _, test := range []struct {
		input, want string
	}{
		{`{"Blocked":[""]}`, "invalid blocked prefix"},
		{`{"Allowed":[""]}`, "invalid allowed endpoint"},
		{`{"Allowed":["192.168.1.50:0"]}`, "invalid allowed endpoint"},
		{`{"Allowed":["[fe80::1%eth0]:8000"]}`, "invalid allowed endpoint"},
	} {
		plan, err := readSandboxLaunch(strings.NewReader(`{"Firewall":` + test.input + `}`))
		if err != nil {
			t.Fatalf("readSandboxLaunch(%s): %v", test.input, err)
		}
		if err := plan.Firewall.install(); err == nil || !strings.HasPrefix(err.Error(), test.want) {
			t.Errorf("install(%s) = %v, want %q", test.input, err, test.want)
		}
	}
}

func TestFirewallExpandsIPv4BlocksForNAT64(t *testing.T) {
	ipv4 := netip.MustParsePrefix("192.168.0.0/16")
	nat64 := netip.MustParsePrefix("64:ff9b::c0a8:0/112")
	policy := Firewall{Blocked: []netip.Prefix{ipv4}}
	rules := policy.outputRules()
	for _, prefix := range []netip.Prefix{ipv4, nat64} {
		want := rejectDestination(prefix)
		if !slices.ContainsFunc(rules, func(rule []expr.Any) bool { return reflect.DeepEqual(rule, want) }) {
			t.Errorf("missing reject rule for %s", prefix)
		}
	}
	if !slices.Equal(policy.Blocked, []netip.Prefix{ipv4}) {
		t.Fatalf("rule generation modified blocked prefixes: %v", policy.Blocked)
	}
}

func TestFirewallUsesFixedNonPublicRanges(t *testing.T) {
	policy := Firewall{Blocked: localPrefixes}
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

func policyBlocks(policy Firewall, address netip.Addr) bool {
	for _, prefix := range policy.Blocked {
		if prefix.Contains(address) {
			return true
		}
	}
	return false
}
