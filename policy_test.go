package main

import (
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/nftables/expr"
)

func TestReadNetworkPolicyRejectsInvalidJSON(t *testing.T) {
	for _, input := range []string{
		``,
		`{`,
		`{"Unknown":true}`,
		`{"Blocked":["invalid"]}`,
	} {
		if _, err := readNetworkPolicy(strings.NewReader(input)); err == nil {
			t.Fatalf("accepted invalid firewall input %q", input)
		}
	}
}

func TestInstallRejectsInvalidPolicyEntries(t *testing.T) {
	for _, test := range []struct {
		input, want string
	}{
		{`{"Blocked":[""]}`, "invalid blocked prefix"},
		{`{"Allowed":[""]}`, "invalid allowed endpoint"},
		{`{"Allowed":["192.168.1.50:0"]}`, "invalid allowed endpoint"},
		{`{"Allowed":["[fe80::1%eth0]:8000"]}`, "invalid allowed endpoint"},
	} {
		policy, err := readNetworkPolicy(strings.NewReader(test.input))
		if err != nil {
			t.Fatalf("readNetworkPolicy(%s): %v", test.input, err)
		}
		if err := policy.Install(); err == nil || !strings.HasPrefix(err.Error(), test.want) {
			t.Errorf("Install(%s) = %v, want %q", test.input, err, test.want)
		}
	}
}

func TestFirewallExpandsIPv4BlocksForNAT64(t *testing.T) {
	ipv4 := netip.MustParsePrefix("192.168.0.0/16")
	nat64 := netip.MustParsePrefix("64:ff9b::c0a8:0/112")
	policy := NetworkPolicy{Blocked: []netip.Prefix{ipv4}}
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
