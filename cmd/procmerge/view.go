//go:build linux

package main

import (
	"context"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"github.com/pompon0/pompon0-qwen/utils"
	"golang.org/x/sys/unix"
)

type procView struct {
	fs.Inode
	pidRoot     utils.AbsPath
	unmounted   chan struct{}
	unmountOnce sync.Once
}

func (v *procView) OnAdd(ctx context.Context) {
	sys := v.NewPersistentInode(ctx, &fs.Inode{}, fs.StableAttr{Mode: fuse.S_IFDIR})
	net := sys.NewPersistentInode(ctx, &fs.Inode{}, fs.StableAttr{Mode: fuse.S_IFDIR})
	sys.AddChild("net", net, false)
	v.AddChild("sys", sys, false)
}

// The bridge calls OnForget on the root when the mount is torn down.
func (v *procView) OnForget() {
	v.unmountOnce.Do(func() { close(v.unmounted) })
}

func (v *procView) Lookup(ctx context.Context, name string, _ *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	if name == "sys" {
		return v.GetChild(name), 0
	}
	if name != "self" && name != "thread-self" && !isPID(name) {
		return nil, syscall.ENOENT
	}
	if isPID(name) {
		info, err := v.pidRoot.Join(name).Lstat()
		if err != nil {
			return nil, fs.ToErrno(err)
		}
		if !info.IsDir() {
			return nil, syscall.ENOENT
		}
	}
	return v.NewInode(ctx, &procProcess{pidRoot: v.pidRoot, name: name}, fs.StableAttr{Mode: fuse.S_IFDIR}), 0
}

func (v *procView) Readdir(context.Context) (fs.DirStream, syscall.Errno) {
	entries, err := os.ReadDir(v.pidRoot.String())
	if err != nil {
		return nil, fs.ToErrno(err)
	}
	visible := []fuse.DirEntry{
		{Name: "self", Mode: fuse.S_IFDIR},
		{Name: "sys", Mode: fuse.S_IFDIR},
		{Name: "thread-self", Mode: fuse.S_IFDIR},
	}
	for _, entry := range entries {
		if entry.IsDir() && isPID(entry.Name()) {
			visible = append(visible, fuse.DirEntry{Name: entry.Name(), Mode: fuse.S_IFDIR})
		}
	}
	return fs.NewListDirStream(visible), 0
}

// Serve a small, read-only set of process metadata. Procfs magic links require
// kernel semantics that these FUSE files cannot provide.
var processFiles = [...]fuse.DirEntry{
	{Name: "comm", Mode: fuse.S_IFREG},
	{Name: "statm", Mode: fuse.S_IFREG},
	{Name: "status", Mode: fuse.S_IFREG},
}

type procProcess struct {
	fs.Inode
	pidRoot utils.AbsPath
	name    string
}

func (p *procProcess) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	for _, entry := range processFiles {
		if name == entry.Name {
			out.Mode = fuse.S_IFREG | 0o444
			return p.NewInode(ctx, &procFile{process: p, name: name}, fs.StableAttr{Mode: fuse.S_IFREG}), 0
		}
	}
	return nil, syscall.ENOENT
}

func (p *procProcess) Readdir(context.Context) (fs.DirStream, syscall.Errno) {
	return fs.NewListDirStream(processFiles[:]), 0
}

func (p *procProcess) path(ctx context.Context) (utils.AbsPath, syscall.Errno) {
	if isPID(p.name) {
		return p.pidRoot.Join(p.name), 0
	}
	caller, ok := fuse.FromContext(ctx)
	if !ok || caller.Pid == 0 {
		return "", syscall.ESRCH
	}
	thread := p.pidRoot.Join(strconv.FormatUint(uint64(caller.Pid), 10))
	if p.name == "thread-self" {
		return thread, 0
	}
	// FUSE gives us the calling thread ID. Resolve its thread group for self.
	status, err := thread.Join("status").ReadFile()
	if err != nil {
		return "", fs.ToErrno(err)
	}
	for line := range strings.Lines(string(status)) {
		if value, ok := strings.CutPrefix(line, "Tgid:"); ok {
			pid := strings.TrimSpace(value)
			if isPID(pid) {
				return p.pidRoot.Join(pid), 0
			}
			break
		}
	}
	return "", syscall.EIO
}

type procFile struct {
	fs.Inode
	process *procProcess
	name    string
}

func (f *procFile) Open(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	if flags&unix.O_ACCMODE != unix.O_RDONLY {
		return nil, 0, syscall.EROFS
	}
	process, errno := f.process.path(ctx)
	if errno != 0 {
		return nil, 0, errno
	}
	data, err := process.Join(f.name).ReadFile()
	if err != nil {
		return nil, 0, fs.ToErrno(err)
	}
	// Resolve at open time and bypass shared caching for the caller-dependent aliases.
	return procSnapshot(data), fuse.FOPEN_DIRECT_IO, 0
}

type procSnapshot []byte

func (s procSnapshot) Read(_ context.Context, dest []byte, offset int64) (fuse.ReadResult, syscall.Errno) {
	if offset < 0 {
		return nil, syscall.EINVAL
	}
	start := int(min(offset, int64(len(s))))
	return fuse.ReadResultData(s[start : start+min(len(dest), len(s)-start)]), 0
}

func isPID(name string) bool {
	pid, err := strconv.ParseInt(name, 10, 32)
	return err == nil && pid > 0 && strconv.FormatInt(pid, 10) == name
}
