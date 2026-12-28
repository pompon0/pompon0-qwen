//go:build linux

package main

import (
	"context"
	"os"
	"strconv"
	"sync"
	"syscall"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"github.com/pompon0/pompon0-qwen/utils"
)

type procView struct {
	fs.Inode
	pidRoot, netRoot utils.AbsPath
	unmounted        chan struct{}
	unmountOnce      sync.Once
}

func (v *procView) OnAdd(ctx context.Context) {
	sys := v.NewPersistentInode(ctx, &fs.Inode{}, fs.StableAttr{Mode: fuse.S_IFDIR})
	net := sys.NewPersistentInode(ctx, &fs.MemSymlink{Data: []byte(v.netRoot)}, fs.StableAttr{Mode: fuse.S_IFLNK})
	sys.AddChild("net", net, false)
	v.AddChild("sys", sys, false)
}

// The bridge calls OnForget on the root when the mount is torn down.
func (v *procView) OnForget() {
	v.unmountOnce.Do(func() { close(v.unmounted) })
}

func (v *procView) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	if name == "sys" {
		return v.GetChild(name), 0
	}
	if name != "self" && name != "thread-self" && !isPID(name) {
		return nil, syscall.ENOENT
	}
	target := v.pidRoot.Join(name)
	if _, err := target.Lstat(); err != nil {
		return nil, fs.ToErrno(err)
	}
	// Following this link returns control to procfs under the caller's own
	// credentials, including when a process opens one of its descriptor links.
	out.Attr.Size = uint64(len(target))
	return v.NewInode(ctx, &fs.MemSymlink{Data: []byte(target), Attr: out.Attr}, fs.StableAttr{Mode: fuse.S_IFLNK}), 0
}

func (v *procView) Readdir(context.Context) (fs.DirStream, syscall.Errno) {
	entries, err := os.ReadDir(v.pidRoot.String())
	if err != nil {
		return nil, fs.ToErrno(err)
	}
	visible := []fuse.DirEntry{
		{Name: "self", Mode: fuse.S_IFLNK},
		{Name: "sys", Mode: fuse.S_IFDIR},
		{Name: "thread-self", Mode: fuse.S_IFLNK},
	}
	for _, entry := range entries {
		if entry.IsDir() && isPID(entry.Name()) {
			visible = append(visible, fuse.DirEntry{Name: entry.Name(), Mode: fuse.S_IFLNK})
		}
	}
	return fs.NewListDirStream(visible), 0
}

func isPID(name string) bool {
	pid, err := strconv.ParseInt(name, 10, 32)
	return err == nil && pid > 0 && strconv.FormatInt(pid, 10) == name
}
