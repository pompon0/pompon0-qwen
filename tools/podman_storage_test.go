package tools

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPodmanImageStores(t *testing.T) {
	if os.Getenv("POMPON_PODMAN_INTEGRATION") != "1" {
		t.Skip("set POMPON_PODMAN_INTEGRATION=1 to test live Podman image storage")
	}
	home := t.TempDir()
	dataHome := filepath.Join(home, ".local/share")
	t.Setenv("XDG_DATA_HOME", dataHome)

	host := Podman{
		executable: "/usr/bin/podman",
		directory:  filepath.Join(t.TempDir(), "podman"),
		imageCache: filepath.Join(dataHome, "containers/storage"),
	}
	hostConfig := filepath.Join(t.TempDir(), "storage.conf")
	config := fmt.Sprintf("[storage]\ndriver = \"vfs\"\n[storage.options]\nadditionalimagestores = [%q]\n", host.imageCache)
	if err := os.WriteFile(hostConfig, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONTAINERS_STORAGE_CONF", hostConfig)

	cacheRoot := filepath.Join(home, ".cache/qwen-box")
	first := NewPodman("/usr/bin/podman", filepath.Join(t.TempDir(), "podman"), cacheRoot)
	second := NewPodman("/usr/bin/podman", filepath.Join(t.TempDir(), "podman"), cacheRoot)
	for _, podman := range []Podman{host, first, second} {
		if err := podman.Prepare(); err != nil {
			t.Fatal(err)
		}
	}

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
	importImage(first, cachedName)

	queryImage := func(podman Podman, name string) string {
		t.Helper()
		output, err := podman.Run(t.Context(), strings.NewReader(""), "images", "--filter=reference="+name, "--format", "{{.ReadOnly}}")
		if err != nil {
			t.Fatal(err)
		}
		return output
	}
	if output := queryImage(second, hostName); output != "" {
		t.Fatalf("host image is visible to the launcher: %q", output)
	}
	if output := queryImage(host, cachedName); output != "" {
		t.Fatalf("launcher image is visible to the host store: %q", output)
	}
	if output := queryImage(second, cachedName); output != "false" {
		t.Fatalf("shared launcher image read-only status = %q, want false", output)
	}

	const container = "qwen-box-image-test"
	output, err := second.Run(t.Context(), strings.NewReader(""), "run", "--name", container, "--pull=never", "--cgroups=disabled", "--network=none", "--userns=host",
		"--mount", BindMount("/usr", "/usr", false), cachedName, "/usr/bin/cat", "/image-name")
	if _, cleanupErr := second.Run(t.Context(), strings.NewReader(""), "rm", "--force", "--ignore", container); cleanupErr != nil {
		t.Error(cleanupErr)
	}
	if err != nil || output != cachedName {
		t.Fatalf("run image %s: output %q, err %v", cachedName, output, err)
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
