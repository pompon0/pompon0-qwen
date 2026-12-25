package main

import (
	"testing"

	"github.com/pompon0/pompon0-qwen/utils"
)

func testTempDir(t *testing.T) utils.AbsPath {
	t.Helper()
	path, err := utils.NewAbsPath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPathOverlapUsesPathBoundaries(t *testing.T) {
	for _, test := range []struct {
		first, second utils.AbsPath
		want          bool
	}{
		{"/work", "/work", true}, {"/work/sub", "/work", true},
		{"/", "/work", true}, {"/work/./sub/", "/work", true},
		{"/work-other", "/work", false}, {"/work/../outside", "/work", false}, {"", "/", false},
	} {
		if forward, reverse := test.first.Overlap(test.second), test.second.Overlap(test.first); forward != test.want || reverse != test.want {
			t.Errorf("overlap for %q and %q = (%t, %t), want %t in both directions", test.first, test.second, forward, reverse, test.want)
		}
	}
}
