package tools

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestPodmanImageStores(t *testing.T) {
	if os.Getenv("POMPON_PODMAN_INTEGRATION") != "1" {
		t.Skip("set POMPON_PODMAN_INTEGRATION=1 to test live Podman image storage")
	}
	for _, driver := range []podmanStorageDriver{podmanOverlay, podmanVFS} {
		t.Run(string(driver), func(t *testing.T) {
			checkPodmanImageStores(t, driver)
		})
	}
}

// checkPodmanImageStores starts images from both stores using a fresh Podman runtime directory.
func checkPodmanImageStores(t *testing.T, driver podmanStorageDriver) {
	t.Helper()
	home := t.TempDir()
	dataHome := filepath.Join(home, ".local/share")
	t.Setenv("XDG_DATA_HOME", dataHome)
	newRun := func(images podmanImages) Podman {
		t.Helper()
		if err := images.prepareCache(); err != nil {
			t.Fatal(err)
		}
		return Podman{executable: "/usr/bin/podman", directory: t.TempDir(), images: images}
	}
	host := newRun(podmanImages{driver: driver, cache: filepath.Join(dataHome, "containers/storage")})
	const hostName = "localhost/qwen-box-host-test:latest"
	const cachedName = "localhost/qwen-box-cache-test:latest"
	importImage := func(podman Podman, name string) {
		t.Helper()
		if _, err := podman.Run(t.Context(), podmanImageFixture(t, name), "import", "-", name); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := podman.Run(context.WithoutCancel(t.Context()), strings.NewReader(""), "image", "rm", name); err != nil {
				t.Error(err)
			}
		})
	}
	importImage(host, hostName)
	images, err := discoverPodmanImages(home)
	if err != nil {
		t.Fatal(err)
	}
	first := newRun(images)
	importImage(first, cachedName)
	second := newRun(images)
	for i, name := range []string{hostName, cachedName} {
		readOnly, err := second.Run(t.Context(), strings.NewReader(""), "images", "--filter=reference="+name, "--format", "{{.ReadOnly}}")
		if err != nil || readOnly != strconv.FormatBool(name == hostName) {
			t.Fatalf("image %s read-only status = %q, err = %v", name, readOnly, err)
		}
		container := fmt.Sprintf("qwen-box-image-test-%d", i)
		output, err := second.Run(t.Context(), strings.NewReader(""), "run", "--name", container, "--pull=never", "--cgroups=disabled", "--network=none", "--userns=host",
			"--mount", BindMount("/usr", "/usr", false), name, "/usr/bin/cat", "/image-name")
		if _, cleanupErr := second.Run(t.Context(), strings.NewReader(""), "rm", "--force", "--ignore", container); cleanupErr != nil {
			t.Error(cleanupErr)
		}
		if err != nil || output != name {
			t.Fatalf("run image %s: output %q, err %v", name, output, err)
		}
	}
}

// podmanImageFixture builds a tiny root filesystem for local image import.
func podmanImageFixture(t *testing.T, name string) io.Reader {
	t.Helper()
	var image bytes.Buffer
	writer := tar.NewWriter(&image)
	for _, link := range []string{"lib", "lib64"} {
		if err := writer.WriteHeader(&tar.Header{Name: link, Typeflag: tar.TypeSymlink, Linkname: "usr/lib", Mode: 0o777}); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.WriteHeader(&tar.Header{Name: "image-name", Mode: 0o644, Size: int64(len(name))}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(writer, name); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return &image
}
