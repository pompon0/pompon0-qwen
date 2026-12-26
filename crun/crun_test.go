package crun

import (
	"strings"
	"testing"

	"github.com/pompon0/pompon0-qwen/utils"
)

func TestCreateRootFSRejectsConflictingEntryTypes(t *testing.T) {
	bundle, err := utils.ResolveAbsPath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	host := utils.Some(bundle)
	file := utils.Some([]byte{})
	link := utils.Some[utils.AbsPath]("/usr/bin")
	for name, mount := range map[string]Mount{
		"host and file":    {Host: host, File: file},
		"host and symlink": {Host: host, Symlink: link},
		"file and symlink": {File: file, Symlink: link},
	} {
		t.Run(name, func(t *testing.T) {
			entries := map[utils.AbsPath]Mount{"/conflict": mount}
			_, err := createRootFS(bundle.Join("rootfs"), bundle.Join("mount-sources"), entries, nil)
			if err == nil || !strings.Contains(err.Error(), `mount "/conflict" can specify at most one`) {
				t.Fatalf("createRootFS() = %v, want conflicting entry types error", err)
			}
		})
	}
}
