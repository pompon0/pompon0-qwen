package tools

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// These host-owned inputs are mounted read-only over writable launcher-owned
// Qwen state. Other host .qwen contents, including manual sessions, are not shared.
var qwenSharedConfiguration = [...]string{
	"settings.json", ".env", "QWEN.md", "commands", "skills", "rules",
}

// QwenConfigPaths returns existing host configuration files and directories for read-only mounts.
func QwenConfigPaths(home string) ([]string, error) {
	var paths []string
	for _, name := range qwenSharedConfiguration {
		path := filepath.Join(home, ".qwen", name)
		if info, err := os.Lstat(path); err == nil {
			if !info.Mode().IsRegular() && !info.IsDir() {
				return nil, fmt.Errorf("Qwen configuration %s must be a regular file or directory", path)
			}
			paths = append(paths, path)
		} else if !os.IsNotExist(err) {
			return nil, fmt.Errorf("Lstat(Qwen configuration): %w", err)
		}
	}
	return paths, nil
}

// PrepareQwenState initializes the private state directory shared across launcher
// executions and repositories, separately from the host's normal .qwen. It seeds credentials
// only when absent, preserving tokens refreshed by earlier launcher sessions.
// Root-relative operations keep sandbox-created symlinks from redirecting
// supervisor writes outside launcher state. Missing host configuration is valid;
// the host .qwen directory and credential files must not be symlinks.
func PrepareQwenState(home, state string) error {
	private, err := os.OpenRoot(state)
	if err != nil {
		return fmt.Errorf("OpenRoot(Qwen state): %w", err)
	}
	defer private.Close()
	host, err := os.OpenRoot(home)
	if err != nil {
		return fmt.Errorf("OpenRoot(host home): %w", err)
	}
	defer host.Close()
	info, err := host.Lstat(".qwen")
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("Lstat(host .qwen): %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("host .qwen must be a directory, not a symlink")
	}
	for _, name := range []string{"oauth_creds.json", "mcp-oauth-tokens.json"} {
		if err := seedQwenCredential(host, private, name); err != nil {
			return err
		}
	}
	return nil
}

// seedQwenCredential publishes a host credential only if the private copy is absent.
func seedQwenCredential(host, private *os.Root, name string) error {
	path := filepath.Join(".qwen", name)
	info, err := host.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("Lstat(%s): %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("host Qwen credential %s must be a regular file", path)
	}
	source, err := host.Open(path)
	if err != nil {
		return fmt.Errorf("Open(%s): %w", path, err)
	}
	defer source.Close()
	// Publish a complete file without replacing an existing credential. Parallel
	// launcher starts must not see a partially copied token or undo a refresh.
	temporary := ".seed-" + rand.Text()
	destination, err := private.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create private credential %s: %w", name, err)
	}
	defer private.Remove(temporary)
	_, copyErr := io.Copy(destination, source)
	closeErr := destination.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		return fmt.Errorf("copy Qwen credential %s: %w", name, err)
	}
	if err := private.Link(temporary, name); err != nil && !os.IsExist(err) {
		return fmt.Errorf("publish Qwen credential %s: %w", name, err)
	}
	return nil
}
