package utils

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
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

// MkdirAll creates the directory and any missing parents without following
// symlinks and returns the cleaned path.
func (p AbsPath) MkdirAll(perm os.FileMode) (AbsPath, error) {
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
	fd, err := p.openOrMkdir(mode)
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
