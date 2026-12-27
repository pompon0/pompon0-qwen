package terminal

import (
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

func TestVerifyStreamRejectsSocket(t *testing.T) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fds[1])
	file := os.NewFile(uintptr(fds[0]), "test socket")
	defer file.Close()
	if _, err := VerifyStream(file); err == nil || err.Error() != "socket descriptors are unsupported" {
		t.Fatalf("VerifyStream() = %v, want socket rejection", err)
	}
}

func TestVerifyStreamRejectsUnsupportedDescriptors(t *testing.T) {
	for _, path := range []string{"/dev/ptmx", "/dev/zero", t.TempDir()} {
		t.Run(path, func(t *testing.T) {
			file, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			if _, err := VerifyStream(file); err == nil {
				t.Fatalf("VerifyStream(%q) accepted an unsupported descriptor", path)
			}
		})
	}
	t.Run("eventfd", func(t *testing.T) {
		fd, err := unix.Eventfd(0, unix.EFD_CLOEXEC)
		if err != nil {
			t.Fatal(err)
		}
		file := os.NewFile(uintptr(fd), "eventfd")
		defer file.Close()
		if _, err := VerifyStream(file); err == nil {
			t.Fatal("VerifyStream accepted an eventfd")
		}
	})
}
