//go:build linux

package main

import (
	"os"
	"strconv"
	"syscall"
	"testing"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
)

func TestProcView(t *testing.T) {
	// Use real procfs entries and dispatch FUSE operations without mounting
	// anything. The full backing tree also exercises the projection's filter.
	view := &procView{pidRoot: "/proc", netRoot: "/proc/sys/net", unmounted: make(chan struct{})}
	filesystem := fs.NewNodeFS(view, &fs.Options{})
	t.Cleanup(filesystem.OnUnmount)
	root := &fuse.InHeader{NodeId: fuse.FUSE_ROOT_ID}
	cancel := t.Context().Done()
	pid := strconv.Itoa(os.Getpid())
	for _, name := range []string{"self", "thread-self", pid} {
		var entry fuse.EntryOut
		if status := filesystem.Lookup(cancel, root, name, &entry); status != fuse.OK {
			t.Fatalf("Lookup(%q): %v", name, status)
		}
		path, status := filesystem.Readlink(cancel, &fuse.InHeader{NodeId: entry.NodeId})
		if status != fuse.OK || string(path) != "/proc/"+name || entry.Mode&syscall.S_IFMT != fuse.S_IFLNK {
			t.Errorf("Readlink(%q) = %q, %v, mode %#o", name, path, status, entry.Mode)
		}
	}
	for _, name := range []string{"config.gz", "interrupts", "cpuinfo", "0", "+1", "01", "../sys"} {
		var entry fuse.EntryOut
		if status := filesystem.Lookup(cancel, root, name, &entry); status != fuse.ENOENT {
			t.Errorf("Lookup(%q) = %v, want ENOENT", name, status)
		}
	}
	var sys, network fuse.EntryOut
	if status := filesystem.Lookup(cancel, root, "sys", &sys); status != fuse.OK || sys.Mode&syscall.S_IFMT != fuse.S_IFDIR {
		t.Fatalf("Lookup(sys) = %v, mode %#o", status, sys.Mode)
	}
	sysNode := &fuse.InHeader{NodeId: sys.NodeId}
	if status := filesystem.Lookup(cancel, sysNode, "net", &network); status != fuse.OK {
		t.Fatalf("Lookup(sys/net): %v", status)
	}
	path, status := filesystem.Readlink(cancel, &fuse.InHeader{NodeId: network.NodeId})
	if status != fuse.OK || string(path) != "/proc/sys/net" {
		t.Errorf("Readlink(sys/net) = %q, %v", path, status)
	}
	if status := filesystem.Lookup(cancel, sysNode, "kernel", &network); status != fuse.ENOENT {
		t.Errorf("Lookup(sys/kernel) = %v, want ENOENT", status)
	}

	stream, errno := view.Readdir(t.Context())
	if errno != 0 {
		t.Fatalf("Readdir(): %v", errno)
	}
	defer stream.Close()
	seen := make(map[string]bool)
	for stream.HasNext() {
		entry, errno := stream.Next()
		if errno != 0 {
			t.Fatalf("Readdir().Next(): %v", errno)
		}
		seen[entry.Name] = true
		if entry.Name != "sys" && entry.Name != "self" && entry.Name != "thread-self" && !isPID(entry.Name) {
			t.Errorf("unexpected directory entry %q", entry.Name)
		}
	}
	for _, name := range []string{"sys", "self", "thread-self", pid} {
		if !seen[name] {
			t.Errorf("missing directory entry %q", name)
		}
	}
}
