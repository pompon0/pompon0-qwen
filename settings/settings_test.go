package settings

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/tcp"
	"github.com/pompon0/pompon0-qwen/utils/yaml"
)

func testTempDir(t *testing.T) utils.AbsPath {
	t.Helper()
	path, err := utils.ResolveAbsPath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func TestParseSandboxes(t *testing.T) {
	home := testTempDir(t)
	t.Setenv("HOME", home.String())
	data := `sandboxes:
  - name: work
    network: [public, 'Model.TEST:8000']
    endpoint: https://model.test:8000/v1
    model: example-model
    apiKey: example-test-key
  - name: local
    home: ~/state/local
    endpoint: "http://localhost:8000/v1?api-version=2026-01-01"
    apiKey: ""
  - name: "on"
    endpoint: https://model.test/v1
`
	config, err := Parse([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	work, ok := (*config)["work"]
	if !ok {
		t.Fatal("work settings are missing")
	}
	if work.Home != home.Join(".cache/qwen-box/work") {
		t.Fatalf("default home = %q", work.Home)
	}
	if !work.Network.AllowedPublic || work.Network.AllowedPrivate ||
		!slices.Equal(work.Network.Endpoints, []tcp.HostPort{{Hostname: "model.test", Port: 8000}}) {
		t.Fatalf("network entries = %v", work.Network)
	}
	if work.Endpoint != "https://model.test:8000/v1" || work.Model != utils.Some("example-model") {
		t.Fatal("configured endpoint or model did not load")
	}
	if work.APIKey != utils.Some("example-test-key") {
		t.Fatal("configured API key did not load")
	}
	local, ok := (*config)["local"]
	if !ok {
		t.Fatal("local settings are missing")
	}
	if local.Home != home.Join("state/local") {
		t.Fatalf("configured home = %q", local.Home)
	}
	if local.Endpoint != "http://localhost:8000/v1?api-version=2026-01-01" {
		t.Fatalf("configured endpoint = %q", local.Endpoint)
	}
	if local.Network.AllowedPublic || local.Network.AllowedPrivate || len(local.Network.Endpoints) != 0 {
		t.Fatalf("default network entries = %v", local.Network)
	}
	if local.Model.IsPresent() || local.APIKey != utils.Some("") {
		t.Fatal("YAML did not distinguish omitted and explicitly empty settings")
	}
	quoted, ok := (*config)["on"]
	if !ok || quoted.APIKey.IsPresent() {
		t.Fatal("quoted sandbox name or omitted API key did not load")
	}
}

func TestParseRejectsInvalidConfig(t *testing.T) {
	for _, test := range []struct {
		data string
		want string
	}{
		{"sandboxes: []\n---\nsandboxes: []\n", "single YAML document"},
		{"sandboxes: [{name: work, typo: example}]", `unknown field "typo"`},
		{"sandboxes: [{endpoint: 'https://gateway.example/v1'}]", `required field "name" is missing`},
		{"sandboxes: [{name: null, endpoint: 'https://gateway.example/v1'}]", "expected a string, got !!null"},
		{`sandboxes: [{name: "", endpoint: 'https://gateway.example/v1'}]`, "invalid sandbox name"},
		{"sandboxes: [{name: work}]", `required field "endpoint" is missing`},
		{`sandboxes: [{name: work, endpoint: ""}]`, "endpoint is required"},
		{`sandboxes: [{name: work, endpoint: " "}]`, "endpoint is required"},
		{"sandboxes: [{name: work, endpoint: null}]", "expected a string, got !!null"},
		{"sandboxes: [{name: work, endpoint: 123}]", "expected a string, got !!int"},
		{"sandboxes: [{name: work, endpoint: 'https://gateway.example/v1', model: 123}]", "expected a string, got !!int"},
		{"sandboxes: [{name: work, endpoint: 'https://gateway.example/v1', network: [null]}]", "expected a string, got !!null"},
		{`sandboxes: [{name: work, endpoint: 'https://gateway.example/v1', home: ""}]`, "path must not be empty"},
		{"sandboxes: [{name: work, endpoint: 'https://gateway.example/v1'}, {name: work, endpoint: 'https://gateway.example/v1'}]", "duplicate sandbox name"},
		{"sandboxes: [{name: ../work, endpoint: 'https://gateway.example/v1'}]", "invalid sandbox name"},
	} {
		if _, err := Parse([]byte(test.data)); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("Parse(%q) = %v, want %q", test.data, err, test.want)
		}
	}
}

func TestParseResolvesSandboxHome(t *testing.T) {
	home := testTempDir(t)
	target := testTempDir(t)
	t.Chdir(home.String())
	t.Setenv("HOME", home.String())
	alias := home.Join("state")
	if err := os.Symlink(target.String(), alias.String()); err != nil {
		t.Fatal(err)
	}

	for _, configured := range []string{"state/work", "~/state/work", alias.Join("work").String()} {
		data, err := yaml.Marshal(configYAML{Sandboxes: []sandboxYAML{{
			Name: "work", Home: yaml.FromOption(utils.Some(configured)), Endpoint: "https://model.test/v1",
		}}})
		if err != nil {
			t.Fatal(err)
		}
		config, err := Parse(data)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := (*config)["work"].Home, target.Join("work"); got != want {
			t.Errorf("resolved home for %q = %q, want %q", configured, got, want)
		}
	}
	if _, err := target.Join("work").Lstat(); !os.IsNotExist(err) {
		t.Fatalf("parsing should leave the sandbox home uncreated, got %v", err)
	}
}

func TestParseNetwork(t *testing.T) {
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
		{entries: []string{"public", "private", "model.test:8000"}, public: true, private: true, endpoints: []string{"model.test:8000"}},
		{entries: []string{"private", "public"}, public: true, private: true},
		{entries: []string{"all:80", "PUBLIC:80", "private:80"}, endpoints: []string{"all:80", "public:80", "private:80"}},
		{entries: []string{"[FD12::50]:8000", "192.168.1.50:11434"}, endpoints: []string{"[fd12::50]:8000", "192.168.1.50:11434"}},
		{entries: []string{"Model.TEST:8000", "192.168.1.50:11434"}, endpoints: []string{"model.test:8000", "192.168.1.50:11434"}},
		{entries: []string{"public", "192.168.1.50:11434", "[::ffff:192.168.1.50]:11434"}, public: true, endpoints: []string{"192.168.1.50:11434", "[::ffff:192.168.1.50]:11434"}},
		{entries: []string{"all", "public", "model.test:8000", "model.test:8000"}, public: true, private: true, endpoints: []string{"model.test:8000", "model.test:8000"}},
	} {
		network, err := parseNetwork(test.entries)
		endpoints := make([]string, len(network.Endpoints))
		for i, endpoint := range network.Endpoints {
			endpoints[i] = endpoint.String()
		}
		if err != nil || network.AllowedPublic != test.public || network.AllowedPrivate != test.private || !slices.Equal(endpoints, test.endpoints) {
			t.Errorf("network(%v) = %+v, %v, want public=%t private=%t endpoints=%v",
				test.entries, network, err, test.public, test.private, test.endpoints)
		}
	}

	for _, entry := range []string{
		"", "none", "PUBLIC", "192.168.1.50",
		"192.168.1.0/24", "http://192.168.1.50:8000", "192.168.1.50:0", "192.168.1.50:65536",
		"[fe80::1%eth0]:8000", "public,", "public,private", "public,model.test:8000", "a:80,b:80", ",", " ", ":8000", "model.test:http",
	} {
		if _, err := parseNetwork([]string{entry}); err == nil {
			t.Errorf("accepted invalid network entry %q", entry)
		}
	}
}
