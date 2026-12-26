package yaml_test

import (
	"strings"
	"testing"

	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/require"
	"github.com/pompon0/pompon0-qwen/utils/yaml"
)

type label string

type entry[T any] struct {
	Name    T                   `yaml:"name"`
	Enabled bool                `yaml:"enabled"`
	Note    yaml.Option[string] `yaml:"note"`
}

type config struct {
	Entries map[string][]entry[label] `yaml:"entries"`
}

func TestGenericStructRoundTrip(t *testing.T) {
	data := []byte(`entries:
  group:
    - {name: "", enabled: false, note: null}
    - {name: "123", enabled: true, note: ""}
`)
	pointer, err := yaml.Unmarshal[*config](data)
	if err != nil {
		t.Fatal(err)
	}
	first, second := pointer.Entries["group"][0], pointer.Entries["group"][1]
	if first.Name != "" || first.Note.ToOption().IsPresent() ||
		second.Name != "123" || !second.Enabled || second.Note.ToOption() != utils.Some("") {
		t.Fatalf("decoded entries = %+v", pointer.Entries["group"])
	}
	encoded, err := yaml.Marshal(pointer)
	if err != nil {
		t.Fatal(err)
	}
	value, err := yaml.Unmarshal[config](encoded)
	if err != nil {
		t.Fatal(err)
	}
	if value.Entries["group"][0] != first || value.Entries["group"][1] != second {
		t.Fatalf("round-trip entries = %+v", value.Entries["group"])
	}
	if _, err := yaml.Marshal(value); err != nil {
		t.Fatal(err)
	}
}

func TestUnmarshalStrict(t *testing.T) {
	type fields struct {
		Name  string              `yaml:"name"`
		Note  yaml.Option[string] `yaml:"note"`
		Count uint8               `yaml:"count"`
	}
	for _, test := range []struct {
		input string
		want  string
	}{
		{"", "got none"},
		{"count: 1", `required field "name" is missing`},
		{"name: null\ncount: 1", "expected a string, got !!null"},
		{"name: text\ncount: 256", "overflows uint8"},
		{"name: text\ncount: 1\nname: duplicate", `duplicate field "name"`},
		{"name: text\ncount: 1\nunknown: true", `unknown field "unknown"`},
		{"name: text\ncount: 1\n---\nname: extra\ncount: 1", "got multiple"},
		{"name: text\ncount: 1\n...\n---\n[", "Decode()"},
	} {
		if _, err := yaml.Unmarshal[fields]([]byte(test.input)); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("Unmarshal(%q) = %v, want %q", test.input, err, test.want)
		}
	}
	got, err := yaml.Unmarshal[fields]([]byte("name: text\ncount: 1\n...\n# trailing comment\n"))
	if err != nil || got != (fields{Name: "text", Count: 1}) {
		t.Fatalf("Unmarshal() = %+v, %v", got, err)
	}
}

func TestFixedWidthIntegers(t *testing.T) {
	type integers struct {
		Signed   int64  `yaml:"signed"`
		Unsigned uint64 `yaml:"unsigned"`
	}
	want := integers{Signed: -1 << 63, Unsigned: 1<<64 - 1}
	data, err := yaml.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	got, err := yaml.Unmarshal[integers](data)
	if err != nil || got != want {
		t.Fatalf("Unmarshal(%q) = %+v, %v, want %+v", data, got, err, want)
	}
}

func TestRejectsInvalidSchemas(t *testing.T) {
	type missingTag struct{ Name string }
	type private struct {
		name string `yaml:"name"`
	}
	type ignoredPrivate struct {
		name string `yaml:"-"`
	}
	type optionOfUnsupported struct {
		Name yaml.Option[chan string] `yaml:"name"`
	}
	type duplicate struct {
		First string `yaml:"name"`
		Last  string `yaml:"name"`
	}
	type omitRequired struct {
		Name string `yaml:"name,omitempty"`
	}
	type recursive struct {
		Children []recursive `yaml:"children"`
	}

	checkInvalidSchema[missingTag](t, "missing a yaml tag")
	checkInvalidSchema[private](t, "is not exported")
	checkInvalidSchema[ignoredPrivate](t, "is not exported")
	checkInvalidSchema[entry[chan string]](t, "no YAML codec")
	checkInvalidSchema[optionOfUnsupported](t, "no YAML codec")
	checkInvalidSchema[utils.Option[string]](t, "missing a yaml tag")
	checkInvalidSchema[duplicate](t, "duplicate yaml field")
	checkInvalidSchema[omitRequired](t, "unsupported yaml options")
	checkInvalidSchema[recursive](t, "recursive YAML type")
	checkInvalidSchema[int](t, "no YAML codec")
	checkInvalidSchema[uint](t, "no YAML codec")
	checkInvalidSchema[uintptr](t, "no YAML codec")
}

func checkInvalidSchema[T any](t *testing.T, want string) {
	t.Helper()
	var value T
	if _, err := yaml.Marshal(value); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("Marshal(%T) = %v, want %q", value, err, want)
	}
	if _, err := yaml.Unmarshal[T]([]byte("{}")); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("Unmarshal[%T] = %v, want %q", value, err, want)
	}
}

func TestUnmarshalAliasesAndMerge(t *testing.T) {
	type row struct {
		Name  string `yaml:"name"`
		Count int32  `yaml:"count"`
	}
	value, err := yaml.Unmarshal[map[string]row]([]byte(`left: &base {name: base, count: 1}
right: {<<: *base, count: 2}
`))
	if err != nil || value["right"] != (row{Name: "base", Count: 2}) {
		t.Fatalf("Unmarshal() = %+v, %v", value, err)
	}
	if _, err := yaml.Unmarshal[map[string]row]([]byte(`left: &base {<<: *base}`)); err == nil || !strings.Contains(err.Error(), "cyclic YAML alias") {
		t.Fatalf("Unmarshal() through a cyclic merge = %v", err)
	}
}

func TestOptionYAML(t *testing.T) {
	type config struct {
		Value   yaml.Option[string] `yaml:"value"`
		Omitted yaml.Option[int64]  `yaml:"omitted"`
	}
	for _, test := range []struct {
		value config
		yaml  string
	}{
		{config{Value: yaml.FromOption(utils.None[string]())}, "{}\n"},
		{config{Value: yaml.FromOption(utils.Some(""))}, "value: \"\"\n"},
		{config{Value: yaml.FromOption(utils.Some("example")), Omitted: yaml.FromOption(utils.Some(int64(0)))}, "value: example\nomitted: 0\n"},
	} {
		data, err := yaml.Marshal(test.value)
		require.NoError(t, err)
		if string(data) != test.yaml {
			t.Errorf("Marshal(%+v) = %q, want %q", test.value, data, test.yaml)
		}
		decoded, err := yaml.Unmarshal[config](data)
		require.NoError(t, err)
		if decoded != test.value {
			t.Errorf("Unmarshal(%q) = %+v, want %+v", data, decoded, test.value)
		}
	}
}

func TestOptionYAMLUsesTaggedFieldNames(t *testing.T) {
	type record struct {
		Name    string        `yaml:"yamlName" json:"-"`
		Ignored chan struct{} `yaml:"-"`
	}
	got, err := yaml.Unmarshal[yaml.Option[record]]([]byte("yamlName: example"))
	if err != nil || got.ToOption() != utils.Some(record{Name: "example"}) {
		t.Fatalf("Unmarshal() = %+v, %v", got, err)
	}
	if _, err := yaml.Unmarshal[yaml.Option[record]]([]byte("name: example")); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("Unmarshal() with an unknown field name = %v", err)
	}
}
