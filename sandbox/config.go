// Package sandbox prepares and runs rootless containers.
package sandbox

import (
	"fmt"
	"net/netip"
	"os"
	"path/filepath"

	"github.com/pompon0/pompon0-qwen/firewall"
	"github.com/pompon0/pompon0-qwen/tools"
	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/ns"
	"github.com/pompon0/pompon0-qwen/utils/tcp"
)

// Config holds the sandbox identity, network policy, host paths, and tools.
type Config struct {
	Home             utils.AbsPath // Home directory inside the container.
	WorkingDirectory utils.AbsPath // Initial working directory inside the container.
	HostTools        tools.Tools   // Host executables used to run the sandbox.
	User             ns.User
	Firewall         firewall.Firewall
	EtcHosts         map[tcp.Host][]netip.Addr     // Resolved endpoints for the sandbox hosts file.
	ExtraMounts      map[utils.AbsPath]tools.Mount // Additional bind mounts keyed by container path.
	ExtraFiles       []*os.File                    // Caller-owned files inherited by the container starting at FD 3.
}

// mounts builds the bind mount table and rejects duplicate destinations.
func (c *Config) mounts() (map[utils.AbsPath]tools.Mount, error) {
	mounts := map[utils.AbsPath]tools.Mount{
		"/dev/net/tun": {Host: "/dev/net/tun", Writable: true},
		"/usr":         {Host: "/usr"},
	}
	// Share only the /etc inputs needed by host tools:
	//   - ssl/certs and ca-certificates provide host CA trust material for TLS.
	// Keep them read-only to protect lookup configuration and certificate trust.
	// Mounting all of /etc would also expose unrelated host configuration and
	// potentially secrets; read-only mounts do not prevent reads. DNS, hosts,
	// and user/group files are generated separately for the sandbox.
	for _, path := range []utils.AbsPath{"/etc/ssl/certs", "/etc/ca-certificates"} {
		if _, err := os.Stat(path.String()); err == nil {
			mounts[path] = tools.Mount{Host: path}
		} else if !os.IsNotExist(err) {
			return nil, fmt.Errorf("Stat(%s): %w", path, err)
		}
	}
	for target, mount := range c.ExtraMounts {
		if !filepath.IsAbs(target.String()) {
			return nil, fmt.Errorf("extra mount destination %q must be absolute", target)
		}
		target = utils.AbsPath(filepath.Clean(target.String()))
		if _, exists := mounts[target]; exists {
			return nil, fmt.Errorf("duplicate mount destination %q", target)
		}
		mounts[target] = mount
	}

	return mounts, nil
}

// Environment sets the container's HOME and inherits TERM, defaulting to xterm-256color.
func (c *Config) Environment() map[string]string {
	term, ok := os.LookupEnv("TERM")
	if !ok {
		term = "xterm-256color"
	}
	return map[string]string{
		"HOME":    c.Home.String(),
		"USER":    "qwen",
		"LOGNAME": "qwen",
		"PATH":    "/usr/bin",
		"LANG":    "C.UTF-8",
		"TERM":    term,
		"TMPDIR":  "/tmp",
	}
}
