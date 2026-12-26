package tools

import (
	"strings"
	"testing"
)

func TestVerifyVersion(t *testing.T) {
	const crunMinimum toolVersion = "v1.32.0"
	const nodeMinimum toolVersion = "v22.0.0"
	for _, test := range []struct {
		output  string
		prefix  string
		minimum toolVersion
		wantErr string
	}{
		{output: "crun version 1.31\n", prefix: "crun version ", minimum: crunMinimum, wantErr: "found 1.31"},
		{output: "crun version 1.32\nspec: 1.0.0\n", prefix: "crun version ", minimum: crunMinimum},
		{output: " crun version 1.32\n", prefix: "crun version ", minimum: crunMinimum, wantErr: "unrecognized version output"},
		{output: "crun version 1.32-rc.1\n", prefix: "crun version ", minimum: crunMinimum, wantErr: "found 1.32-rc.1"},
		{output: "crun version 1.32+custom\n", prefix: "crun version ", minimum: crunMinimum},
		{output: "crun version 1.100\n", prefix: "crun version ", minimum: crunMinimum},
		{output: "v21.7.3\n", minimum: nodeMinimum, wantErr: "found v21.7.3"},
		{output: "v22.0.0-rc.1\n", minimum: nodeMinimum, wantErr: "found v22.0.0-rc.1"},
		{output: "v22.0.0\n", minimum: nodeMinimum},
		{output: "\nv22.0.0\n", minimum: nodeMinimum, wantErr: "unrecognized version output"},
		{output: "v22.0.0 \n", minimum: nodeMinimum, wantErr: "unrecognized version output"},
		{output: "unknown\n", minimum: nodeMinimum, wantErr: "unrecognized version output"},
	} {
		err := verifyVersion(test.output, test.prefix, test.minimum)
		if test.wantErr == "" {
			if err != nil {
				t.Errorf("verifyVersion(%q) = %v, want success", test.output, err)
			}
		} else if err == nil || !strings.Contains(err.Error(), test.wantErr) {
			t.Errorf("verifyVersion(%q) = %v, want %q", test.output, err, test.wantErr)
		}
	}
}
