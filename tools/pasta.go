package tools

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"strconv"
	"time"

	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/ns"
	"github.com/pompon0/pompon0-qwen/utils/scope"
)

const pastaTAP = "qwen-tap"

var pastaNetworks = [...]struct {
	address netip.Prefix
	gateway netip.Addr
}{
	{netip.MustParsePrefix("10.0.2.100/24"), netip.MustParseAddr("10.0.2.2")},
	{netip.MustParsePrefix("fd00:2::100/64"), netip.MustParseAddr("fd00:2::2")},
}

// Pasta connects the prepared sandbox TAP to sockets in the caller's network namespace.
type Pasta struct {
	executable       utils.AbsPath
	networkNamespace ns.NetNS
	ready            utils.Once
}

// NewPasta prepares a relay for a single run against the target network namespace.
func NewPasta(executable utils.AbsPath, networkNamespace ns.NetNS) *Pasta {
	return &Pasta{executable: executable, networkNamespace: networkNamespace, ready: utils.NewOnce()}
}

// WaitForReady waits for Run to finish checking the TAP configuration.
func (p *Pasta) WaitForReady(ctx context.Context) error {
	return p.ready.Recv(ctx)
}

// Run starts pasta in the caller's network namespace. Pasta creates a TAP in
// the target namespace, configures its addresses and routes, and relays traffic
// between that TAP and sockets in the caller's namespace.
// After pasta writes its PID file, Run checks the TAP configuration in
// the target namespace before signaling readiness. Canceling ctx stops and reaps
// the process. Run removes the PID file and retains the private log on failure.
func (p *Pasta) Run(ctx context.Context) (err error) {
	path, err := os.MkdirTemp("/tmp", "qwen-box-pasta-")
	if err != nil {
		return fmt.Errorf("MkdirTemp(pasta runtime): %w", err)
	}
	directory, err := utils.NewAbsPath(path)
	if err != nil {
		return errors.Join(fmt.Errorf("NewAbsPath(pasta runtime): %w", err), os.RemoveAll(path))
	}
	pidFile := directory.Join("pasta.pid")
	logPath := directory.Join("pasta.log")
	keepLog := false
	defer func() {
		if keepLog {
			if cleanupErr := os.Remove(pidFile.String()); cleanupErr != nil && !os.IsNotExist(cleanupErr) {
				err = errors.Join(err, fmt.Errorf("Remove(pasta PID file): %w", cleanupErr))
			}
			return
		}
		if cleanupErr := os.RemoveAll(path); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("RemoveAll(pasta runtime): %w", cleanupErr))
		}
	}()
	logFile, err := os.OpenFile(logPath.String(), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("OpenFile(pasta log): %w", err)
	}
	defer logFile.Close()
	err = scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error {
			cmd := p.command(ctx, pidFile)
			cmd.Stdout, cmd.Stderr = logFile, logFile
			err := cmd.Run()
			if ctx.Err() != nil {
				return nil
			}
			if err != nil {
				return fmt.Errorf("pasta(): %w", err)
			}
			return errors.New("pasta exited before the sandbox stopped")
		})
		startup, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		for {
			if data, err := os.ReadFile(pidFile.String()); err == nil && len(data) > 0 {
				break
			}
			if err := utils.Sleep(startup, 20*time.Millisecond); err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return fmt.Errorf("wait for pasta readiness: %w", err)
			}
		}
		if err := p.probePastaTAPConfig(startup); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("probePastaTAP(%s): %w", p.networkNamespace.Path(), err)
		}
		p.ready.Send()
		<-ctx.Done()
		return nil
	})
	if err != nil {
		keepLog = true
		return fmt.Errorf("pasta log %s: %w", logPath, err)
	}
	return nil
}

func (p *Pasta) command(ctx context.Context, pidFile utils.AbsPath) *exec.Cmd {
	ipv4, ipv6 := pastaNetworks[0], pastaNetworks[1]
	cmd := exec.CommandContext(ctx, p.executable.String(),
		"--foreground", "--quiet", "--netns-only", "--netns", p.networkNamespace.Path().String(), "--no-netns-quit",
		"--runas", "0:0", "--pid", pidFile.String(), "--config-net", "--ns-ifname", pastaTAP,
		// Distinct guest addresses keep explicitly allowed local endpoints reachable.
		"-a", ipv4.address.Addr().String(), "-n", strconv.Itoa(ipv4.address.Bits()), "-g", ipv4.gateway.String(),
		"-a", ipv6.address.Addr().String(), "-g", ipv6.gateway.String(), "--no-map-gw",
		"--dns", "none", "--search", "none", "-t", "none", "-u", "none", "-T", "none", "-U", "none")
	// pasta selects its mode from argv[0], even when the executable resolves to passt.
	cmd.Args[0] = "pasta"
	return cmd
}
