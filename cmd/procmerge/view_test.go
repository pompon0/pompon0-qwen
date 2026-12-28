//go:build linux

package main

import (
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
)

func TestProcView(t *testing.T) {
	// Use real procfs entries and dispatch FUSE operations without mounting
	// anything. The full backing tree also exercises the projection's filter.
	view := &procView{pidRoot: "/proc", unmounted: make(chan struct{})}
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
		if entry.Mode&syscall.S_IFMT != fuse.S_IFDIR {
			t.Fatalf("Lookup(%q) mode = %#o, want directory", name, entry.Mode)
		}
		var file fuse.EntryOut
		dir := &fuse.InHeader{NodeId: entry.NodeId}
		if status := filesystem.Lookup(cancel, dir, "status", &file); status != fuse.OK {
			t.Fatalf("Lookup(%s/status): %v", name, status)
		}
		if status := filesystem.Lookup(cancel, dir, "exe", &fuse.EntryOut{}); status != fuse.ENOENT {
			t.Errorf("Lookup(%s/exe) = %v, want ENOENT", name, status)
		}
		in := fuse.InHeader{NodeId: file.NodeId, Caller: fuse.Caller{Pid: uint32(os.Getpid())}}
		var opened fuse.OpenOut
		if status := filesystem.Open(cancel, &fuse.OpenIn{InHeader: in}, &opened); status != fuse.OK {
			t.Fatalf("Open(%s/status): %v", name, status)
		}
		if opened.OpenFlags&fuse.FOPEN_DIRECT_IO == 0 {
			t.Errorf("Open(%s/status) did not disable caching", name)
		}
		buf := make([]byte, 4096)
		result, status := filesystem.Read(cancel, &fuse.ReadIn{InHeader: in, Fh: opened.Fh, Size: uint32(len(buf))}, buf)
		if status != fuse.OK {
			t.Fatalf("Read(%s/status): %v", name, status)
		}
		data, status := result.Bytes(buf)
		result.Done()
		filesystem.Release(cancel, &fuse.ReleaseIn{InHeader: in, Fh: opened.Fh})
		if status != fuse.OK || !strings.Contains(string(data), "\nTgid:\t"+pid+"\n") {
			t.Errorf("Read(%s/status) did not report TGID %s (status %v)", name, pid, status)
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
	if status := filesystem.Lookup(cancel, sysNode, "net", &network); status != fuse.OK || network.Mode&syscall.S_IFMT != fuse.S_IFDIR {
		t.Fatalf("Lookup(sys/net) = %v, mode %#o", status, network.Mode)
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
