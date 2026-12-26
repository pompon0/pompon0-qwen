package utils

import (
	"encoding/json"
	"testing"

	"github.com/pompon0/pompon0-qwen/utils/require"
	"github.com/pompon0/pompon0-qwen/utils/yaml"
	sigsyaml "sigs.k8s.io/yaml"
)

func testJSON[T any](t *testing.T, want T) {
	enc, err := json.Marshal(want)
	require.NoError(t, err)
	t.Logf("%s", enc)
	var got T
	require.NoError(t, json.Unmarshal(enc, &got))
	require.NoError(t, TestDiff(want, got))
}

func TestOptionJSON(t *testing.T) {
	type a struct {
		X Option[int]
		Y Option[string]
	}
	type b struct {
		X Option[int]    `json:"X,omitzero"`
		Y Option[string] `json:"Y,omitzero"`
	}
	testJSON(t, &a{})
	testJSON(t, &a{Some(1), Some("a")})
	testJSON(t, &b{})
	testJSON(t, &b{Some(1), Some("a")})
}

func TestOptionYAML(t *testing.T) {
	type config struct {
		Value   Option[string] `json:"value"`
		Omitted Option[int]    `json:"omitted,omitzero"`
	}
	for _, test := range []struct {
		value config
		yaml  string
	}{
		{config{}, "value: null\n"},
		{config{Value: Some("")}, "value: \"\"\n"},
		{config{Value: Some("example"), Omitted: Some(0)}, "omitted: 0\nvalue: example\n"},
	} {
		data, err := yaml.Marshal(test.value)
		require.NoError(t, err)
		if string(data) != test.yaml {
			t.Errorf("Marshal(%+v) = %q, want %q", test.value, data, test.yaml)
		}
		decoded, err := yaml.Unmarshal[config](data)
		require.NoError(t, err)
		require.NoError(t, TestDiff(test.value, decoded))
	}
}

func TestOptionYAMLNullClearsExistingValue(t *testing.T) {
	value := struct {
		Cleared Option[string] `json:"cleared"`
		Omitted Option[string] `json:"omitted"`
	}{Cleared: Some("old"), Omitted: Some("old")}
	require.NoError(t, sigsyaml.UnmarshalStrict([]byte("cleared: null\n"), &value))
	if value.Cleared != None[string]() || value.Omitted != Some("old") {
		t.Fatalf("decoded optional values = %+v", value)
	}
}
