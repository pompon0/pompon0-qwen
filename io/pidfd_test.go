package io

import (
	"os"
	"os/exec"
	"testing"

	"golang.org/x/sys/unix"
)

func TestPIDFDReportsReapedProcess(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "/usr/bin/true")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	descriptor, openErr := unix.PidfdOpen(cmd.Process.Pid, 0)
	waitErr := cmd.Wait()
	if openErr != nil {
		t.Fatal(openErr)
	}
	pid := &PIDFD{file: os.NewFile(uintptr(descriptor), "test pidfd")}
	defer pid.Close()
	if waitErr != nil {
		t.Fatal(waitErr)
	}
	if exited, err := pid.Exited(); err != nil || !exited {
		t.Fatalf("Exited for reaped process returned %t, %v", exited, err)
	}
}
