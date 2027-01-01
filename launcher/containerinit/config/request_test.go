package config

import (
	"bytes"
	"encoding/json"
	"net/netip"
	"reflect"
	"strings"
	"testing"

	"github.com/pompon0/pompon0-qwen/endpoint"
	"github.com/pompon0/pompon0-qwen/firewall"
	"github.com/pompon0/pompon0-qwen/settings"
	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/tcp"
)

func TestQwenSessionConfigRejectsInvalidPaths(t *testing.T) {
	for _, request := range []Session{
		{Canary: "relative-canary", EntryPoint: "bin/qwen"},
		{Canary: "/host/canary", EntryPoint: "/absolute/qwen"},
		{Canary: "/host/canary", EntryPoint: "../outside/qwen"},
	} {
		if err := request.Verify(); err == nil {
			t.Errorf("Verify(%+v) accepted an invalid path", request)
		}
	}
}

func TestQwenSessionConfigRequiresSelectedSandbox(t *testing.T) {
	session := Session{Canary: "/tmp/host-canary", EntryPoint: "bin/qwen"}
	if err := session.Verify(); err == nil || !strings.Contains(err.Error(), "requires a selected sandbox") {
		t.Fatalf("Verify() = %v, want missing sandbox error", err)
	}
}

func TestContainerConfigurationRoundTrip(t *testing.T) {
	want := Request{
		DryRun: true,
		Session: Session{
			Canary: "/tmp/host-canary", EntryPoint: "bin/qwen",
			LaunchDevpts: 123,
			Selected: &settings.Sandbox{
				Harness: settings.QwenCode, Home: "/home/sandbox", Protocol: endpoint.OpenAIChatCompletions, URL: "https://model.test/v1",
				Model: utils.Some("model-a"), APIKey: utils.Some("test-key"),
				Network: settings.Network{AllowedPrivate: true, Endpoints: []tcp.HostPort{{Hostname: "model.test", Port: 443}}},
			},
			Policy: firewall.Firewall{AllowedPrivate: true, Allowed: []netip.AddrPort{netip.MustParseAddrPort("192.0.2.1:443")}},
		},
	}
	var input bytes.Buffer
	if err := json.NewEncoder(&input).Encode(want); err != nil {
		t.Fatal(err)
	}
	var got Request
	decoder := json.NewDecoder(&input)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatal("container request changed after encoding and decoding")
	}
}
