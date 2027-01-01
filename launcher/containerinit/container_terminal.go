package containerinit

import (
	"context"
	"fmt"
	"slices"
	"syscall"

	"github.com/pompon0/pompon0-qwen/terminal"
	"golang.org/x/sys/unix"
)

// Workload describes the command and its additional environment assignments.
type Workload struct {
	Args []string
	Env  []string
}

// Run starts the workload with a private PTY when an inherited
// stream is a terminal.
func (workload Workload) Run(ctx context.Context) (int, error) {
	upstream := terminal.StdTerminal()
	discovered, err := upstream.Get()
	if err != nil {
		return 0, fmt.Errorf("Get(upstream): %w", err)
	}
	first, hasTerminal := discovered.Get()
	if !hasTerminal {
		return executeWorkload(ctx, workload, upstream, syscall.SysProcAttr{Setpgid: true})
	}
	upstreamFD := int(first.Fd())
	childTerminalFD := slices.Index(upstream[:], first)
	// Init owns the upstream console, so updates to its size generate SIGWINCH.
	// The workload starts its own session on the downstream PTY.
	if err := unix.IoctlSetInt(upstreamFD, unix.TIOCSCTTY, 0); err != nil {
		return 0, fmt.Errorf("attach upstream controlling terminal: %w", err)
	}
	var status int
	err = upstream.WithRelay(ctx, terminal.WorkloadMode, func(ctx context.Context, files terminal.Terminal) error {
		// Ctty refers to the child's stdio slot after exec maps its descriptors.
		attributes := syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: childTerminalFD}
		var err error
		status, err = executeWorkload(ctx, workload, files, attributes)
		return err
	})
	return status, err
}
