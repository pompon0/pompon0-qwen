# qwen-box

A rootless Linux launcher for Qwen Code.
It runs rootless Podman with an explicitly assembled root filesystem and no
container image. Programs and libraries come from read-only host mounts. Podman
provides process and filesystem isolation. Podman uses pasta for networking,
and the launcher installs an nftables destination policy before starting Qwen.

## Arch Linux package

The planned AUR package is `qwen-box-git`. Its recipe is in
[`packaging/aur`](packaging/aur/README.md); it can be submitted after the GitHub
repository is public. It is not published to the AUR yet.

The package builds from source with Go 1.27.3 or later and installs the launcher
at `/usr/bin/qwen-box`. Pacman manages its sandbox dependencies, including
Node.js 22 or later and npm. The launcher prepares Qwen Code with npm before
starting the sandbox. Run as your ordinary user with working rootless Podman
and crun on a Linux kernel with
nftables support. The sandbox preserves the caller’s UID and GID with Podman’s
`keep-id` mode. One UID/GID mapping suffices for this one-user rootfs.

The launcher runs rootless Podman with crun and `--cgroups=disabled`.
Each launch gets a private Podman runtime directory and container store under
the launcher's temporary directory. Podman uses those paths for startup,
execution, and cleanup, independently of the caller's `XDG_RUNTIME_DIR`.
The launcher gives Podman read-only image access to the default rootless
overlay or VFS store under `$XDG_DATA_HOME/containers/storage` or
`~/.local/share/containers/storage`. New images go to the launcher’s shared
cache at `~/.cache/qwen-box-podman/`, with a separate store per driver.

Rootless pasta needs access to `/dev/net/tun`. Podman also passes that device
into the sandbox. Access to the device is subject to the kernel's namespace
capability checks.

Pasta reads and writes Ethernet frames through a TAP interface inside the
sandbox. On the host side it opens ordinary TCP and UDP sockets and relays
traffic in userspace. A TCP connection from the sandbox therefore has a
separate host-side handshake. A veth pair would carry packets directly between
the two network namespaces in the kernel, preserving the end-to-end TCP
connection. [Pasta architecture](https://passt.top/passt/about/#pasta)

## Run in a Git repository

```sh
cd /path/to/project
qwen-box health-check
qwen-box
```

The nearest `.git` directory or file selects the repository subtree. The project
is writable, with its root `.git` directory or file mounted read-only to protect
repository metadata. This also covers the `.git` files used by worktrees and
submodules; nested repositories select their own root. Metadata referenced by a
`.git` file outside the selected repository is not automatically exposed.
Marker symlinks are rejected. Searching stops before `/`. Starting from a
repository subdirectory preserves the same resolved absolute path inside the
sandbox. Directories outside Git repositories are rejected; no custom approval
marker is needed.

## Usage and configuration

* `qwen-box [options] [qwen] [-- arguments...]` forwards arguments after `--` to Qwen.
* `qwen-box health-check` tests filesystem, privileges, networking, and installation/execution of the selected Qwen version.
* `qwen-box help` prints help without starting the sandbox.
* `--qwen-version VERSION` selects a published npm version or dist-tag; put it before `--`.
* `--localnet host:port,...` explicitly allows local TCP and UDP endpoints; omit it for no local exceptions.

Launcher flags may appear before or after the optional mode, but must precede
`--`. The launcher recognizes `--qwen-version`, `--localnet`, and `--help`/`-h`. Model and
endpoint flags belong to Qwen and must follow `--`. Unknown launcher flags and
extra positional arguments before `--` are rejected. Arguments after `--` are
forwarded unchanged and cannot select a launcher mode or change the endpoint
used to configure the firewall.

```sh
qwen-box -- --prompt "Review this repository"
qwen-box -- --help  # Qwen help
qwen-box --help     # launcher help
```

### Qwen version and installation

The default version is `latest`. Select a specific release or npm dist-tag at startup:

```sh
qwen-box                              # latest
qwen-box --qwen-version 0.26.1         # specific release
qwen-box --qwen-version latest qwen -- --model your-model
qwen-box --qwen-version 0.26.1 health-check
```

Before starting the sandbox, the launcher uses npm to install the selected Qwen
package and its dependencies in a private per-launch directory, with npm
lifecycle scripts disabled. npm stores downloads in the host's
`~/.cache/qwen-box-npm`, shared across launcher runs and repositories. npm checks
the registry for updated tags on every launch. The version flag accepts version
numbers and dist-tags for `@qwen-code/qwen-code`.

The entire sandbox `~/.cache` is backed by the host's `~/.cache/qwen-box`,
shared across launcher executions and repositories. Your ordinary host cache is
not mounted. XDG variables are neither set nor inherited; tools use their normal
defaults derived from `HOME`, including `~/.cache`. npm uses its `npm`
subdirectory. Go uses `go-build` for build results and `go/pkg/mod` for
downloaded modules, with `GOPATH` set to the cache's `go` subdirectory.
`GOCACHE` and `GOMODCACHE` are neither set nor inherited; Go derives their defaults
from `HOME` and `GOPATH`. Tools that
use `~/.cache` directly also use the isolated cache. Cache paths from the host
environment are not inherited. Existing host cache files are left untouched.

The launcher mounts the installation read-only at `/opt/qwen-code`. After
installing the firewall, it starts Qwen's entry point directly with Node.js in
the project working directory and forwards Qwen arguments unchanged.

### Qwen configuration

Configure the model, endpoint, and authentication in your normal host
`~/.qwen/settings.json`. No `OPENAI_*` shell exports are required.

- `HOME` keeps the resolved host home path; the entire host home is not mounted.
- Sandbox `~/.qwen` uses the shared writable host directory
  `~/.local/state/qwen-box` directly, with no extra `qwen/` level.
- Existing host `~/.qwen/settings.json`, `.env`, `QWEN.md`, `commands/`, `skills/`,
  and `rules/` are mounted read-only at the same paths inside sandbox `.qwen`.
  Edit these inputs on the host. Configuration entries must not be symlinks.
- Host `oauth_creds.json` and `mcp-oauth-tokens.json` are copied from `~/.qwen`
  into launcher state with mode 0600 only when the destination files are absent.
  Host credentials must be regular files. Qwen can refresh the copies without
  changing host files; later launches preserve refreshed tokens.
- After authenticating again on the host, remove the relevant credential copy
  directly from `~/.local/state/qwen-box/` to seed it on the next launch.
- Sessions, logs, temporary files, and other Qwen runtime writes persist in
  shared launcher state. Manual host Qwen sessions are not mounted.
- If host configuration is absent, Qwen can create launcher-owned configuration.
  Qwen settings and credentials never grant local network access; use the explicit
  launcher `--localnet` flag for firewall exceptions.
- The host `.qwen` directory must not be a symlink. New launcher state and cache
  directories use mode 0700; existing directory permissions are unchanged.

### Persistent and temporary storage

Mounts below use `host source → sandbox destination`; `~` means the resolved
host home path.

- Selected repository → same absolute path: writable, with the original host
  working directory preserved.
- Repository's root `.git` → same path: read-only overlay on the project mount.
- `~/.local/state/qwen-box/` → `~/.qwen/`: writable state shared across all
  launcher executions and repositories.
- Selected host `~/.qwen/` configuration entries → the same paths inside
  sandbox `.qwen`: read-only overlays on the writable launcher state.
- `~/.cache/qwen-box/` → `~/.cache/`: the entire writable cache directory,
  shared across all launcher executions and repositories.
- `/usr` → the same path: read-only host programs and libraries.
- `/etc/ssl/certs` and `/etc/ca-certificates` → the same paths, when present:
  read-only host CA trust material for TLS verification.
- Other host `/etc` contents are not mounted: read-only access would still
  expose unrelated configuration and potentially secrets. DNS, hosts, and
  user/group files are generated for the sandbox instead.
- `/dev/net/tun` → sandbox `/dev/net/tun` via Podman’s device option.
- Launcher executable → `/opt/qwen-box`: read-only launcher and health-check.
- Per-launch Qwen installation → `/opt/qwen-code`: read-only package and dependencies.
- `/tmp/qwen-box-run-*/rootfs/` → `/`: a read-only skeleton for one launch.
- Fresh Podman tmpfs mounts → `/tmp` and `/run`: writable temporary storage,
  discarded with the container.
- The launcher removes `/tmp/qwen-box-run-*` on normal exit, errors, or
  handled cancellation. A crash or `SIGKILL` can leave it behind.
- Host `XDG_*` and `TMPDIR` variables do not relocate launcher storage. Ordinary
  host caches and manual Qwen sessions remain separate.
- All home-relative paths above are derived from the resolved host home:
  shared state and cache sources, `.qwen` configuration and mount destinations,
  sandbox `HOME`, XDG paths, npm/Go cache paths, and the generated passwd entry.
  State and cache paths are computed when needed rather than stored separately
  in `Config`.
- Legacy state/cache directories and the previous nested `qwen/` layout are
  left untouched. Only the current paths above are used as mount sources.

### Model configuration example

Configure an Ollama model in the host's `~/.qwen/settings.json`:

```json
{
  "modelProviders": {
    "openai": [{
      "id": "your-model",
      "baseUrl": "http://192.168.1.50:11434/v1",
      "envKey": "OLLAMA_API_KEY"
    }]
  },
  "env": {
    "OLLAMA_API_KEY": "ollama"
  },
  "security": {
    "auth": { "selectedType": "openai" }
  },
  "model": { "name": "your-model" }
}
```

The `ollama` value is a placeholder for a server without authentication. For a
provider requiring a real API key, Qwen can load it from the host's shared
`~/.qwen/.env` file using the variable named by `envKey`.
See [Qwen Code authentication](https://github.com/QwenLM/qwen-code/blob/main/docs/users/configuration/auth.md)
for provider and credential configuration.

Host environment variables are cleared. As an optional alternative, the launcher
forwards `OPENAI_BASE_URL`, `OPENAI_API_KEY`, and `OPENAI_MODEL` when already set,
and uses the host `TERM`.

### Network access

Public IPv4 and IPv6 TCP and UDP egress is allowed. A fixed blacklist blocks private and
special-use address ranges in both families, including loopback, link-local,
CGNAT, multicast, and reserved/documentation ranges. Host interfaces and routes
are not inspected: public addresses remain allowed even when assigned to the
host or used on a directly connected network. Each blacklist prefix has its own
nftables rule; overlapping prefixes are valid without sorting or merging.
The host resolves names supplied with `--localnet` before launch. The launcher
writes their addresses to `/etc/hosts`. For other names,
the sandbox queries Cloudflare's public DNS at `1.1.1.1` or
`2606:4700:4700::1111`, subject to the same egress firewall as other traffic.
Public IPv6 connectivity depends on the host's IPv6 routes.

Local access is controlled by the launcher's explicit `--localnet` flag.

- Use comma-separated `IP:port` or `dns:port` endpoints, with brackets around IPv6.
  Each entry allows both TCP and UDP on the specified port.
- For the Ollama configuration above, run
  `qwen-box --localnet=192.168.1.50:11434`.
- For multiple servers, use
  `qwen-box --localnet=192.168.1.50:11434,[fd12::50]:8000 -- --prompt "Review this"`.
- For hostnames, use `qwen-box --localnet=ollama.lan:11434`.
- Entries must include a numeric nonzero port. URLs, CIDRs, scoped IPv6
  addresses, and empty entries are rejected. `--localnet=` explicitly allows none.
- Hostname entries are resolved on the host. Each resolved IPv4 and IPv6
  address goes into the sandbox's `/etc/hosts` and is allowed on the specified
  port for TCP and UDP. Lookup failure aborts startup.
- Only explicitly listed or resolved IP addresses and ports bypass the private
  address blocks. Repeating the flag replaces the previous list.
- Qwen configuration, credentials, forwarded environment variables, and arguments
  after `--` cannot grant exceptions. The launcher does not parse model settings.
- List private model endpoints in `--localnet`, including those configured
  through `OPENAI_BASE_URL`. Relaunch to refresh lookup results and exceptions.
- Loopback connections stay inside the sandbox. Access to non-loopback local
  addresses follows the normal port-specific policy.

When installing the firewall, the launcher applies IPv4 destination blocks to
their equivalents under the well-known NAT64 prefix.

## Code layout

| File | Responsibility |
| --- | --- |
| `main.go` | CLI entry point, launcher flags, command validation, help, signals, and exit status |
| `config.go` | Git repository discovery, state paths, environment |
| `network.go` | Explicit localnet parsing and DNS resolution |
| `tools/tools.go` | Host executable discovery |
| `tools/podman.go`, `tools/podman_storage.go` | Podman commands, bind mounts, runtime and image storage |
| `tools/qwen.go`, `tools/qwen_state.go` | Qwen version selection, npm commands, shared configuration, and credential seeding |
| `policy.go` | nftables destination policy and explicit localnet TCP/UDP exceptions |
| `sandbox.go` | Minimal rootfs, explicit host mounts, and Podman command arguments |
| `templates/` | Embedded templates for sandbox files |
| `supervisor.go` | Podman setup, workload execution, cancellation, and container cleanup |
| `check.go` | Native Go sandbox health-check, including Qwen installation and execution |
| `packaging/aur/` | AUR recipe, metadata, and publishing workflow |

The launcher registers version, localnet, and help flags with `pflag`, selects
the optional mode from launcher positional arguments, and passes only arguments
after `--` to Qwen without inspecting them.
The launcher is mounted read-only inside every sandbox for health checks.

## Isolation boundary

The launcher runs a rootless Podman container with `--rootfs` pointing to a
fresh mount skeleton. It contains directory mount points, symlinks, and generated
`/etc` files, with no built or downloaded image or OS installation. The launcher
owns this directory and its cleanup; Podman uses it as an externally managed
root filesystem. The host's `/` is not mounted as the container root. Host
`/usr`, including Node.js and npm, is mounted read-only; the project, shared
launcher cache, and shared launcher Qwen state remain writable. Podman supplies
private PID/IPC/UTS/network namespaces, an init process, a read-only root
filesystem, and its standard seccomp restrictions.
All workload capabilities are dropped in the sandbox user namespace. The
workload can create a child user namespace with its own network namespace and
map its UID and GID there.

The launcher renders `/etc/hosts` with localhost and endpoint entries,
`/etc/hostname` with `qwen-box`, and minimal `/etc/passwd` and `/etc/group`
entries for `qwen`. The sandbox uses glibc’s default lookup order, checking
`/etc/hosts` first and falling back to the public resolvers in `/etc/resolv.conf`.
The passwd entry and `HOME` use the resolved host home path. `/bin`, `/sbin`,
`/lib`, and `/lib64` are symlinks into the read-only `/usr` mount. Selected host
certificate directories are also mounted read-only.

Podman mounts fresh writable tmpfs filesystems over `/tmp` and `/run` with
`nosuid,nodev`. These hide the corresponding skeleton directories and do not
expose the host's temporary files. The root filesystem is read-only, so directory
permissions alone would not make those paths writable. These tmpfs filesystems
are separate from the launcher's `/tmp/qwen-box-run-*` directory and
disappear when the container is removed.

Initially only a trusted `sleep` process runs. The launcher uses
`podman unshare` to enter Podman’s rootless user namespace. The firewall
setup process enters the container’s private network namespace and installs
nftables rules there. Qwen starts via ordinary `podman exec` after setup exits
successfully.

The launcher attempts to remove the container after the workload exits, fails,
or is canceled. Abrupt termination such as
`SIGKILL` bypasses the launcher’s cleanup.

The project, shared launcher cache, and shared launcher Qwen state are writable. The
project's root `.git` directory or file, selected host Qwen configuration,
`/usr`, and selected system configuration are read-only. Temporary mounts are ephemeral.
Qwen can delete project files and transmit data to allowed internet destinations.
Allowed internet services can relay traffic elsewhere. Podman applies its
standard seccomp profile; the launcher sets no resource quotas. Remote MCP
services have their own scope.

## Validation

```sh
go test -race ./...
go vet ./...
```

Tests cover policy, project selection, environment filtering, credential seeding,
sandbox plans, and Podman startup/failure/cancellation handling. The
`health-check` mode checks actual filesystem/network isolation, writable
project/cache/Qwen state, and Node.js and selected Qwen version execution on a
configured Linux host.

A live integration test creates and removes a rootless container using local test
servers, checks filesystem/privilege isolation, and verifies explicit
IPv4/IPv6 localnet TCP/UDP-port exceptions. It also verifies the preserved
working directory, read-only Git metadata and host settings, writable session
state, independent credential replacement, and persistent isolated caches. It
uses a test executable inside the container. Each address-family test needs a
non-loopback address on the host.

```sh
POMPON_PODMAN_INTEGRATION=1 go test -run '^TestPodmanIntegration$' -v .
```

The image-store integration test starts local fixture images with networking
disabled. It checks read-only host image access and cache reuse across two
private Podman stores.

```sh
POMPON_PODMAN_INTEGRATION=1 go test -run '^TestPodmanImageStores$' -v ./tools
```
