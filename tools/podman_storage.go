package tools

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/pompon0/pompon0-qwen/utils"
)

type podmanStorageDriver string

const (
	podmanOverlay podmanStorageDriver = "overlay"
	podmanVFS     podmanStorageDriver = "vfs"
)

type podmanImages struct {
	driver podmanStorageDriver
	cache  string
	host   utils.Option[string]
}

// discoverPodmanImages uses the driver of the default rootless image store when it exists.
func discoverPodmanImages(home string) (podmanImages, error) {
	dataHome := os.Getenv("XDG_DATA_HOME")
	if !filepath.IsAbs(dataHome) {
		dataHome = filepath.Join(home, ".local/share")
	}
	host := filepath.Join(dataHome, "containers/storage")
	images := podmanImages{driver: podmanVFS}
	for _, driver := range []podmanStorageDriver{podmanOverlay, podmanVFS} {
		path := filepath.Join(host, string(driver)+"-images")
		info, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return podmanImages{}, fmt.Errorf("Stat(host Podman image directory %s): %w", path, err)
		}
		if !info.IsDir() {
			return podmanImages{}, fmt.Errorf("host Podman image path %s must be a directory", path)
		}
		images.driver = driver
		images.host = utils.Some(host)
		break
	}
	images.cache = filepath.Join(home, ".cache/qwen-box-podman", string(images.driver))
	return images, nil
}

// prepareCache creates the shared writable store and checks that it is separate from the host store.
func (images podmanImages) prepareCache() error {
	if host, ok := images.host.Get(); ok {
		resolvedHost, err := filepath.EvalSymlinks(host)
		if err != nil {
			return fmt.Errorf("EvalSymlinks(host Podman image store): %w", err)
		}
		resolvedCache, err := resolveCachePath(images.cache)
		if err != nil {
			return err
		}
		if containsPath(resolvedHost, resolvedCache) || containsPath(resolvedCache, resolvedHost) {
			return errors.New("Podman image cache and host image store must be in separate directories")
		}
	}
	if err := os.MkdirAll(images.cache, 0o700); err != nil {
		return fmt.Errorf("MkdirAll(Podman image cache): %w", err)
	}
	return nil
}

// containsPath reports whether path is equal to or below directory.
func containsPath(directory, path string) bool {
	relative, err := filepath.Rel(directory, path)
	return err == nil && filepath.IsLocal(relative)
}

// resolveCachePath resolves the existing prefix of the cache path before creating directories.
func resolveCachePath(path string) (string, error) {
	for parent := path; ; parent = filepath.Dir(parent) {
		resolved, err := filepath.EvalSymlinks(parent)
		if err == nil {
			return filepath.Join(resolved, path[len(parent):]), nil
		}
		if !errors.Is(err, os.ErrNotExist) || parent == filepath.Dir(parent) {
			return "", fmt.Errorf("EvalSymlinks(Podman image cache %s): %w", parent, err)
		}
	}
}
