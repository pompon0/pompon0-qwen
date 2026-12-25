// Package sandbox prepares and runs rootless containers.
package sandbox

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"

	"github.com/pompon0/pompon0-qwen/firewall"
	"github.com/pompon0/pompon0-qwen/host"
	"github.com/pompon0/pompon0-qwen/tools"
	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/ns"
	"github.com/pompon0/pompon0-qwen/utils/tcp"
)

// Config holds the sandbox identity, network policy, host paths, and tools.
type Config struct {
	Host *host.Config

	User        ns.User
	Firewall    firewall.Firewall
	EtcHosts    map[tcp.Host][]netip.Addr     // Resolved endpoints for the sandbox hosts file.
	ExtraMounts map[utils.AbsPath]tools.Mount // Additional bind mounts keyed by container path.
}

// mounts builds the bind mount table, rejects duplicate destinations, and prepares
// the persistent sandbox home outside the project.
func (c *Config) mounts() (map[utils.AbsPath]tools.Mount, error) {
	mounts := map[utils.AbsPath]tools.Mount{
		c.Host.Home():    {Host: c.Host.Home().Join(".cache/qwen-box"), Writable: true},
		c.Host.Project(): {Host: c.Host.Project(), Writable: true},
		"/dev/net/tun":   {Host: "/dev/net/tun", Writable: true},
		"/usr":           {Host: "/usr"},
	}
	// Protect repository metadata within the otherwise writable project.
	// A bind mount also supports the .git file used by worktrees/submodules.
	gitPath := c.Host.ProjectGit()
	mounts[gitPath] = tools.Mount{Host: gitPath}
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

	homeMount := mounts[c.Host.Home()]
	if homeMount.Host.Overlap(c.Host.Project()) {
		return nil, fmt.Errorf("sandbox home %s overlaps the project %s", homeMount.Host, c.Host.Project())
	}
	// TODO: it would be nice for mounts() to have no side effects.
	resolvedHome, err := homeMount.Host.MkdirAll(0o700)
	if err != nil {
		return nil, fmt.Errorf("MkdirAll(sandbox home): %w", err)
	}
	if resolvedHome.Overlap(c.Host.Project()) {
		return nil, fmt.Errorf("sandbox home %s overlaps the project %s", resolvedHome, c.Host.Project())
	}
	homeMount.Host = resolvedHome
	mounts[c.Host.Home()] = homeMount
	return mounts, nil
}

// Discover finds the host configuration and sets the default firewall.
// The caller supplies the user IDs collected before entering the setup namespace.
func Discover(user ns.User) (*Config, error) {
	if uid := os.Geteuid(); uid != 0 {
		return nil, fmt.Errorf("sandbox supervisor requires effective UID 0 in the setup user namespace, got %d", uid)
	}
	if user.UID == 0 {
		return nil, errors.New("run as your ordinary host user, without sudo")
	}
	hostConfig, err := host.DiscoverConfig()
	if err != nil {
		return nil, err
	}
	return &Config{
		Host: hostConfig,
		User: user,
		Firewall: firewall.Firewall{
			Blocked: firewall.LocalPrefixes,
			// Setup GID 0 maps to the workload's original GID in its user namespace.
			PingGroupRange: utils.Some(firewall.PingGroupRange{Low: 0, High: 0}),
		},
	}, nil
}

// Environment derives the sandbox environment from the host home and allowlisted
// host variables. It uses fixed defaults, inherits TERM (default xterm-256color),
// and forwards OPENAI_BASE_URL, OPENAI_API_KEY, and OPENAI_MODEL, including
// explicitly empty values.
func (c *Config) Environment() map[string]string {
	term, ok := os.LookupEnv("TERM")
	if !ok {
		term = "xterm-256color"
	}
	env := map[string]string{
		"HOME":    c.Host.Home().String(),
		"USER":    "qwen",
		"LOGNAME": "qwen",
		"PATH":    "/usr/bin",
		"LANG":    "C.UTF-8",
		"TERM":    term,
		"TMPDIR":  "/tmp",
	}
	for _, name := range []string{"OPENAI_BASE_URL", "OPENAI_API_KEY", "OPENAI_MODEL"} {
		if value, ok := os.LookupEnv(name); ok {
			env[name] = value
		}
	}
	return env
}
