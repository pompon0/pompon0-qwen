package utils

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/sys/unix"
)

// AbsPath is a filesystem path rooted at /. Its zero value is unset.
type AbsPath string

// Getwd returns the absolute working directory with symlinks resolved.
func Getwd() (AbsPath, error) {
	path, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("Getwd(): %w", err)
	}
	return evalSymlinks(path)
}

// UserHomeDir returns the absolute home directory with symlinks resolved.
func UserHomeDir() (AbsPath, error) {
	path, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("UserHomeDir(): %w", err)
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("home path %q must be absolute", path)
	}
	return evalSymlinks(path)
}

// ResolveAbsPath expands ~ and resolves a path against the working directory.
// It resolves symlinks in existing components and allows a missing suffix.
// Empty paths and paths with surrounding whitespace are invalid.
func ResolveAbsPath(path string) (AbsPath, error) {
	if path == "" {
		return "", errors.New("path must not be empty")
	}
	if strings.TrimSpace(path) != path {
		return "", fmt.Errorf("path %q must not have surrounding whitespace", path)
	}
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("UserHomeDir(): %w", err)
		}
		path = home.String() + path[1:]
	} else if !filepath.IsAbs(path) {
		cwd, err := Getwd()
		if err != nil {
			return "", err
		}
		path = cwd.String() + "/" + path
	}
	return resolvePath(path)
}

func resolvePath(path string) (AbsPath, error) {
	resolved, err := evalSymlinks(path)
	if !errors.Is(err, os.ErrNotExist) {
		return resolved, err
	}
	parent, name := filepath.Split(strings.TrimRight(path, "/"))
	if name == "." || name == ".." {
		return "", err
	}
	p, parentErr := resolvePath(parent)
	if parentErr != nil {
		return "", parentErr
	}
	candidate := AbsPath(filepath.Join(p.String(), name))
	// A dangling symlink exists even though EvalSymlinks reported ENOENT.
	if _, statErr := candidate.Lstat(); !errors.Is(statErr, os.ErrNotExist) {
		return evalSymlinks(candidate.String())
	}
	return candidate, nil
}

func (p AbsPath) String() string { return string(p) }

// Join appends a path and cleans the result like filepath.Join, even if the
// appended path starts with a slash. It returns an unset path if p is unset
// or the appended path has surrounding whitespace.
func (p AbsPath) Join(path string) AbsPath {
	if p == "" || strings.TrimSpace(path) != path {
		return ""
	}
	return AbsPath(filepath.Join(string(p), path))
}

// Rel returns the path to target relative to p.
func (p AbsPath) Rel(target AbsPath) (string, error) {
	return filepath.Rel(string(p), string(target))
}

// Overlap reports whether either path contains the other, including equality.
// It compares path components without resolving symlinks.
func (p AbsPath) Overlap(other AbsPath) bool {
	if p == "" || other == "" {
		return false
	}
	separator := string(filepath.Separator)
	first := strings.TrimSuffix(filepath.Clean(string(p)), separator) + separator
	second := strings.TrimSuffix(filepath.Clean(string(other)), separator) + separator
	return strings.HasPrefix(first, second) || strings.HasPrefix(second, first)
}

// Dir returns the parent directory and whether one exists.
func (p AbsPath) Dir() (AbsPath, bool) {
	if p == "" {
		return "", false
	}
	path := filepath.Clean(string(p))
	parent := filepath.Dir(path)
	if parent == path {
		return "", false
	}
	return AbsPath(parent), true
}

func evalSymlinks(path string) (AbsPath, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("EvalSymlinks(%s): %w", path, err)
	}
	return AbsPath(resolved), nil
}

func openNoSymlinks(dir int, path string, flags uint64) (int, error) {
	fd, err := unix.Openat2(dir, path, &unix.OpenHow{
		Flags:   flags | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_NO_SYMLINKS,
	})
	if err != nil {
		return -1, &os.PathError{Op: "openat2", Path: path, Err: err}
	}
	return fd, nil
}

func (p AbsPath) open(flags uint64) (int, error) {
	if !filepath.IsAbs(p.String()) {
		return -1, &os.PathError{Op: "openat2", Path: p.String(), Err: os.ErrInvalid}
	}
	return openNoSymlinks(unix.AT_FDCWD, p.String(), flags)
}

// Lstat returns metadata for the final component itself, including for symlinks.
// It rejects symlinks in parent components.
func (p AbsPath) Lstat() (os.FileInfo, error) {
	fd, err := p.open(unix.O_PATH | unix.O_NOFOLLOW)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), p.String())
	defer file.Close()
	return file.Stat()
}

// Open opens p for reading. It follows symlinks, including procfs magic links.
// The caller must close the returned file.
func (p AbsPath) Open() (*os.File, error) {
	fd, err := p.OpenFD()
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), p.String()), nil
}

// OpenFD opens p read-only with close-on-exec and follows symlinks.
// The caller must close the returned descriptor.
func (p AbsPath) OpenFD() (int, error) {
	if !filepath.IsAbs(p.String()) {
		return -1, &os.PathError{Op: "open", Path: p.String(), Err: os.ErrInvalid}
	}
	fd, err := unix.Open(p.String(), unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, &os.PathError{Op: "open", Path: p.String(), Err: err}
	}
	return fd, nil
}

// ReadFile reads the entire file at p and rejects symlinks in the path.
func (p AbsPath) ReadFile() ([]byte, error) {
	fd, err := p.open(unix.O_RDONLY)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), p.String())
	defer file.Close()
	return io.ReadAll(file)
}

// OpenRoot opens the directory as a filesystem root without following symlinks
// in p. The caller must close it.
func (p AbsPath) OpenRoot() (*os.Root, error) {
	fd, err := p.open(unix.O_PATH | unix.O_DIRECTORY)
	if err != nil {
		return nil, err
	}
	defer unix.Close(fd)
	// os.OpenRoot takes a pathname. Reopen the pinned directory via procfs.
	root, err := os.OpenRoot(fmt.Sprintf("/proc/self/fd/%d", fd))
	if err != nil {
		return nil, fmt.Errorf("OpenRoot(%s): %w", p, err)
	}
	return root, nil
}

// MoveMount moves the mount tree referenced by mount onto the existing path p.
// The tree may be detached or already attached. The caller owns the descriptor.
func (p AbsPath) MoveMount(mount *os.File) error {
	if !filepath.IsAbs(p.String()) {
		return &os.PathError{Op: "move_mount", Path: p.String(), Err: os.ErrInvalid}
	}
	err := unix.MoveMount(int(mount.Fd()), "", unix.AT_FDCWD, p.String(), unix.MOVE_MOUNT_F_EMPTY_PATH)
	runtime.KeepAlive(mount)
	if err != nil {
		return fmt.Errorf("MoveMount(%s): %w", p, err)
	}
	return nil
}

// CloneMount clones source and attaches the clone at p. The caller owns source,
// which can refer to an attached path or a detached mount. A read-only bind also
// sets nosuid, nodev, and noexec on the clone before it becomes visible at p.
func (p AbsPath) CloneMount(source *os.File, readonly bool) error {
	fd, err := unix.OpenTree(int(source.Fd()), "", unix.AT_EMPTY_PATH|unix.OPEN_TREE_CLONE|unix.OPEN_TREE_CLOEXEC)
	runtime.KeepAlive(source)
	if err != nil {
		return fmt.Errorf("OpenTree(bind %q onto %s): %w", source.Name(), p, err)
	}
	mount := os.NewFile(uintptr(fd), "bind mount")
	defer mount.Close()
	if readonly {
		attr := unix.MountAttr{
			Attr_set: unix.MOUNT_ATTR_RDONLY | unix.MOUNT_ATTR_NOSUID | unix.MOUNT_ATTR_NODEV | unix.MOUNT_ATTR_NOEXEC,
		}
		if err := unix.MountSetattr(fd, "", unix.AT_EMPTY_PATH, &attr); err != nil {
			return fmt.Errorf("MountSetattr(read-only %s): %w", source.Name(), err)
		}
	}
	return p.MoveMount(mount)
}

// Unmount lazily detaches the mount at p and its submounts. Independent bind
// mounts and detached clones can continue to use the tree.
func (p AbsPath) Unmount() error {
	if !filepath.IsAbs(p.String()) {
		return &os.PathError{Op: "unmount", Path: p.String(), Err: os.ErrInvalid}
	}
	if err := unix.Unmount(p.String(), unix.MNT_DETACH); err != nil {
		return fmt.Errorf("Unmount(%s): %w", p, err)
	}
	return nil
}

func mkdirMode(perm os.FileMode) uint32 {
	mode := uint32(perm.Perm())
	if perm&os.ModeSticky != 0 {
		mode |= unix.S_ISVTX
	}
	if perm&os.ModeSetgid != 0 {
		mode |= unix.S_ISGID
	}
	if perm&os.ModeSetuid != 0 {
		mode |= unix.S_ISUID
	}
	return mode
}

// Mkdir creates one directory. Its parent must exist and contain no symlinks.
func (p AbsPath) Mkdir(perm os.FileMode) error {
	parent, name := filepath.Split(strings.TrimRight(p.String(), "/"))
	if name == "" && filepath.IsAbs(p.String()) {
		return &os.PathError{Op: "mkdirat", Path: p.String(), Err: os.ErrExist}
	}
	dir, err := AbsPath(parent).open(unix.O_PATH | unix.O_DIRECTORY)
	if err != nil {
		return err
	}
	defer unix.Close(dir)
	if err := unix.Mkdirat(dir, name, mkdirMode(perm)); err != nil {
		return &os.PathError{Op: "mkdirat", Path: p.String(), Err: err}
	}
	return nil
}

// MkdirAll creates the directory and any missing parents without following
// symlinks and returns the cleaned path.
func (p AbsPath) MkdirAll(perm os.FileMode) (AbsPath, error) {
	fd, err := p.openOrMkdir(mkdirMode(perm))
	if err != nil {
		return "", err
	}
	unix.Close(fd)
	return AbsPath(filepath.Clean(p.String())), nil
}

func (p AbsPath) openOrMkdir(mode uint32) (int, error) {
	const dirFlags = unix.O_PATH | unix.O_DIRECTORY
	fd, err := p.open(dirFlags)
	if !errors.Is(err, os.ErrNotExist) {
		return fd, err
	}
	parent, name := filepath.Split(strings.TrimRight(p.String(), "/"))
	if name == "." || name == ".." {
		return -1, err
	}
	dir, err := AbsPath(parent).openOrMkdir(mode)
	if err != nil {
		return -1, err
	}
	defer unix.Close(dir)
	if err := unix.Mkdirat(dir, name, mode); err != nil && !errors.Is(err, os.ErrExist) {
		return -1, &os.PathError{Op: "mkdirat", Path: p.String(), Err: err}
	}
	return openNoSymlinks(dir, name, dirFlags)
}
