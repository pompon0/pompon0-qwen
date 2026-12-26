package main

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/tcp"
)

func writeSandboxSettings(t *testing.T, home utils.AbsPath, data string) utils.AbsPath {
	t.Helper()
	if _, err := home.Join(settingsDir).MkdirAll(0o700); err != nil {
		t.Fatal(err)
	}
	path := home.Join(settingsPath)
	if err := os.WriteFile(path.String(), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadNamedSandboxSettings(t *testing.T) {
	home := testTempDir(t)
	data := `sandboxes:
  work:
    network: [public, 'Model.TEST:8000']
    endpoint: https://model.test:8000/v1
    model: example-model
    apiKey: example-test-key
  local:
    home: ~/state/local
    apiKey: ""
  "on": {}
`
	path := writeSandboxSettings(t, home, data)
	work, err := loadSandboxSettings(home, "work")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := work.homePath(home, "work"); err != nil || got != home.Join(".cache/qwen-box/work") {
		t.Fatalf("default home = %q, %v", got, err)
	}
	if !work.Network.public || work.Network.private ||
		!slices.Equal(work.Network.endpoints, []tcp.HostPort{{Hostname: "model.test", Port: 8000}}) {
		t.Fatalf("network entries = %v", work.Network)
	}
	if work.Endpoint.Or("") != "https://model.test:8000/v1" || work.Model.Or("") != "example-model" {
		t.Fatal("configured endpoint or model did not load")
	}
	if work.APIKey.Or("") != "example-test-key" {
		t.Fatal("configured API key did not load")
	}
	local, err := loadSandboxSettings(home, "local")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := local.homePath(home, "local"); err != nil || got != home.Join("state/local") {
		t.Fatalf("configured home = %q, %v", got, err)
	}
	if local.Network.public || local.Network.private || len(local.Network.endpoints) != 0 {
		t.Fatalf("default network entries = %v", local.Network)
	}
	if local.Endpoint.IsPresent() || local.Model.IsPresent() || local.APIKey != utils.Some("") {
		t.Fatal("YAML did not distinguish omitted and explicitly empty settings")
	}
	if _, err := loadSandboxSettings(home, "unknown"); err == nil {
		t.Fatal("accepted an unconfigured sandbox")
	}
	if _, err := loadSandboxSettings(home, "on"); err != nil {
		t.Fatalf("quoted sandbox name did not load: %v", err)
	}

	if err := os.WriteFile(path.String(), []byte(strings.Replace(data, "example-model", "updated-model", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	work, err = loadSandboxSettings(home, "work")
	if err != nil || work.Model.Or("") != "updated-model" {
		t.Fatalf("reloaded model = %q, %v", work.Model.Or(""), err)
	}
}

func TestSandboxSettingsRejectsMultipleDocuments(t *testing.T) {
	home := testTempDir(t)
	writeSandboxSettings(t, home, "sandboxes: {work: {}}\n---\nsandboxes: {other: {}}\n")
	if _, err := loadSandboxSettings(home, "work"); err == nil || !strings.Contains(err.Error(), "single YAML document") {
		t.Fatalf("loadSandboxSettings() = %v, want a single-document error", err)
	}
}

func TestSandboxSettingsRejectsUnknownFields(t *testing.T) {
	home := testTempDir(t)
	writeSandboxSettings(t, home, "sandboxes:\n  work:\n    typo: example\n")
	if _, err := loadSandboxSettings(home, "work"); err == nil || !strings.Contains(err.Error(), `unknown field "typo"`) {
		t.Fatalf("loadSandboxSettings() = %v, want unknown field", err)
	}
}

func TestSandboxHomePath(t *testing.T) {
	home := testTempDir(t)
	configured := testTempDir(t)
	settings := sandboxSettings{Home: utils.Some(configured.String())}
	if got, err := settings.homePath(home, "work"); err != nil || got != configured {
		t.Fatalf("absolute home = %q, %v", got, err)
	}
	settings.Home = utils.Some("relative")
	if got, err := settings.homePath(home, "work"); err == nil {
		t.Fatalf("accepted relative home %q", got)
	}
}

func TestSandboxNetworkSettings(t *testing.T) {
	for _, test := range []struct {
		entries   []string
		public    bool
		private   bool
		endpoints []string
	}{
		{},
		{entries: []string{"public"}, public: true},
		{entries: []string{"private"}, private: true},
		{entries: []string{"private", "model.test:8000"}, private: true, endpoints: []string{"model.test:8000"}},
		{entries: []string{"public", "private", "model.test:8000"}, public: true, private: true},
		{entries: []string{"private", "public"}, public: true, private: true},
		{entries: []string{"[FD12::50]:8000", "192.168.1.50:11434"}, endpoints: []string{"192.168.1.50:11434", "[fd12::50]:8000"}},
		{entries: []string{"Model.TEST:8000", "192.168.1.50:11434"}, endpoints: []string{"192.168.1.50:11434", "model.test:8000"}},
		{entries: []string{"public", "192.168.1.50:11434", "[::ffff:192.168.1.50]:11434"}, public: true, endpoints: []string{"192.168.1.50:11434"}},
		{entries: []string{"all", "public", "model.test:8000"}, public: true, private: true},
	} {
		data, err := json.Marshal(test.entries)
		if err != nil {
			t.Fatal(err)
		}
		var network networkSettings
		err = json.Unmarshal(data, &network)
		endpoints := mapSlice(network.endpoints, tcp.HostPort.String)
		if err != nil || network.public != test.public || network.private != test.private || !slices.Equal(endpoints, test.endpoints) {
			t.Errorf("network(%v) = %+v, %v, want public=%t private=%t endpoints=%v",
				test.entries, network, err, test.public, test.private, test.endpoints)
		}
	}

	for _, entry := range []string{
		"", "none", "PUBLIC", "all:80", "PUBLIC:80", "private:80", "192.168.1.50",
		"192.168.1.0/24", "http://192.168.1.50:8000", "192.168.1.50:0", "192.168.1.50:65536",
		"[fe80::1%eth0]:8000", "public,", "public,private", "a:80,b:80", ",", " ", ":8000", "model.test:http",
	} {
		data, err := json.Marshal([]string{entry})
		if err != nil {
			t.Fatal(err)
		}
		var network networkSettings
		if err := json.Unmarshal(data, &network); err == nil {
			t.Errorf("accepted invalid network entry %q", entry)
		}
	}
}
