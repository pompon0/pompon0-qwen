package utils

import (
	"encoding/json"
	"testing"

	"github.com/pompon0/pompon0-qwen/utils/require"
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

func TestOptionJSONNullClearsExistingValue(t *testing.T) {
	value := struct {
		Cleared Option[string] `json:"cleared"`
		Omitted Option[string] `json:"omitted"`
	}{Cleared: Some("old"), Omitted: Some("old")}
	require.NoError(t, json.Unmarshal([]byte(`{"cleared": null}`), &value))
	if value.Cleared != None[string]() || value.Omitted != Some("old") {
		t.Fatalf("decoded optional values = %+v", value)
	}
}
