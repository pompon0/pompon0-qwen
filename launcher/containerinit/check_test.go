package containerinit

import (
	"errors"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"

	qio "github.com/pompon0/pompon0-qwen/io"
	"github.com/pompon0/pompon0-qwen/terminal"
	"github.com/pompon0/pompon0-qwen/utils"
	"golang.org/x/sys/unix"
)

func TestVerifyCapabilitiesWithRealProc(t *testing.T) {
	const child = "POMPON_TEST_REAL_PROC_STATUS"
	switch os.Getenv(child) {
	case "dropped":
		if err := VerifyCapabilities(); err != nil {
			t.Fatal(err)
		}
		return
	case "retained":
		if err := VerifyCapabilities(); err == nil {
			t.Fatal("accepted a process with capabilities")
		}
		return
	}

	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	setpriv, err := exec.LookPath("setpriv")
	if err != nil && !errors.Is(err, exec.ErrNotFound) {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name    string
		command []string
	}{
		{name: "retained", command: []string{executable}},
		{name: "dropped", command: []string{setpriv, "--bounding-set=-all", "--inh-caps=-all", "--ambient-caps=-all", executable}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.command[0] == "" {
				t.Skip("setpriv is needed to drop the child's capability sets")
			}
			cmd := exec.CommandContext(t.Context(), test.command[0], append(test.command[1:], "-test.run=^TestVerifyCapabilitiesWithRealProc$")...)
			cmd.Env = append(cmd.Environ(), child+"="+test.name)
			cmd.SysProcAttr = &syscall.SysProcAttr{
				Cloneflags:  unix.CLONE_NEWUSER,
				UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
				GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
			}
			output, err := cmd.CombinedOutput()
			if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES) {
				t.Skipf("cannot create a child user namespace: %v", err)
			}
			if err != nil {
				t.Fatalf("verify real /proc/self/status: %v\n%s", err, output)
			}
		})
	}
}

func TestProbeWritableDirectoryCleansUp(t *testing.T) {
	dir := utils.AbsPath(t.TempDir())
	if err := ProbeWritableDirectory(dir); err != nil {
		t.Fatal(err)
	}
	files, err := os.ReadDir(dir.String())
	if err != nil || len(files) != 0 {
		t.Fatalf("temporary file left behind: %v, %v", files, err)
	}
}

func TestVerifyTerminalIsolationRejectsSharedDevpts(t *testing.T) {
	launchDevpts, err := terminal.ReadDevPtsFilesystemID()
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyTerminalIsolation(launchDevpts); err == nil || !strings.Contains(err.Error(), "shares the launcher's devpts filesystem") {
		t.Fatalf("verifyTerminalIsolation() = %v, want shared devpts error", err)
	}
}

func TestProbeEgress(t *testing.T) {
	listener, err := qio.ListenTCP("tcp4", net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	reachable := []netip.AddrPort{listener.Addr().(*net.TCPAddr).AddrPort()}
	if err := ProbeEgress(t.Context(), nil, reachable); err != nil {
		t.Fatalf("reachable allowed destination: %v", err)
	}
	if err := ProbeEgress(t.Context(), reachable, reachable); err == nil {
		t.Fatal("accepted a reachable blocked destination")
	}
}
