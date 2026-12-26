package utils

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// AbsPath is a filesystem path rooted at /. Its zero value is unset.
type AbsPath string

// Getwd returns the absolute working directory with symlinks resolved.
func Getwd() (AbsPath, error) {
	path, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("Getwd(): %w", err)
	}
	return NewAbsPath(path)
}

// UserHomeDir returns the absolute home directory with symlinks resolved.
func UserHomeDir() (AbsPath, error) {
	path, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("UserHomeDir(): %w", err)
	}
	return NewAbsPath(path)
}

// NewAbsPath checks that a path is absolute and resolves all symlinks.
func NewAbsPath(path string) (AbsPath, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("path %q must be absolute", path)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("EvalSymlinks(%s): %w", path, err)
	}
	return AbsPath(resolved), nil
}

func (p AbsPath) String() string { return string(p) }

// Join appends a path and cleans the result like filepath.Join, even if the
// appended path starts with a slash.
func (p AbsPath) Join(path string) AbsPath {
	if p == "" {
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

// EvalSymlinks resolves the path through the filesystem.
func (p AbsPath) EvalSymlinks() (AbsPath, error) {
	return NewAbsPath(string(p))
}

// Lstat returns file information for the path itself, including for symlinks.
func (p AbsPath) Lstat() (os.FileInfo, error) {
	return os.Lstat(string(p))
}

// ReadFile reads the entire file at p.
func (p AbsPath) ReadFile() ([]byte, error) {
	return os.ReadFile(string(p))
}

// OpenRoot opens the directory as a filesystem root. The caller must close it.
func (p AbsPath) OpenRoot() (*os.Root, error) {
	return os.OpenRoot(string(p))
}

// MkdirAll creates the directory and any missing parents and returns the resolved path.
func (p AbsPath) MkdirAll(perm os.FileMode) (AbsPath, error) {
	if err := os.MkdirAll(string(p), perm); err != nil {
		return "", err
	}
	return p.EvalSymlinks()
}
