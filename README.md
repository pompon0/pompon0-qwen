# qwen-box

A rootless Linux launcher for Qwen Code.
It runs crun directly with an OCI bundle and a generated root filesystem.
Programs and libraries come from read-only host mounts. The launcher creates the
network namespace, installs its nftables firewall, and starts pasta before
running crun.

## Arch Linux package

The planned AUR package is `qwen-box-git`. Its recipe is in
[`packaging/aur`](packaging/aur/README.md); it can be submitted after the GitHub
repository is public. It is not published to the AUR yet.

The package builds from source with Go 1.27.3 or later and installs the launcher
at `/usr/bin/qwen-box`. Pacman manages its sandbox dependencies, including
Node.js 22 or later and npm. The launcher prepares Qwen Code with npm before
starting the sandbox. Run as your ordinary user on a Linux kernel with user
namespaces, nftables, and recursive read-only bind mounts. The launcher maps the
caller’s UID and GID to 0 in the setup user namespace because crun’s management
path requires namespace root. `CrunConfig.Run` reports an error for any other effective
UID. The OCI bundle maps those IDs back to the caller’s original UID and GID in
the workload namespace, preserving host workspace ownership. Each map uses a
single UID and GID.

crun runs with cgroups disabled and keeps the OCI bundle and runtime state in a
private temporary directory. The launcher owns the root filesystem and
health-check files. Pasta owns its readiness PID file in a separate directory.

Rootless pasta needs access to `/dev/net/tun`. The OCI bundle also bind mounts
that device into the sandbox for nested networking. Access is subject to the
kernel’s namespace capability checks.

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

Before starting the sandbox, the launcher uses `npm exec` to prepare the
selected release in the host's configured npm cache.
Preparation skips package lifecycle scripts and looks up updated tags on every
launch. The launcher mounts only the selected installation read-only at
`/opt/qwen-code` and starts its entry point directly with Node.js.

Tool caches persist in the sandbox's writable home. Downloads are subject to
the egress firewall. The launcher starts Qwen in the project working directory
and forwards its arguments.

### Qwen configuration

Configure Qwen and sign in from inside qwen-box. The launcher creates
`~/.cache/qwen-box/.qwen` on the host before starting the container.

- Sandbox settings, sessions, and credentials persist across launches in the
  host's `~/.cache/qwen-box/.qwen`. Manual Qwen runs use the host's own
  `~/.qwen`.
- Use `--localnet` to allow a model endpoint through the sandbox firewall.
- The sandbox `.qwen` directory must be a directory. Newly created state and
  cache directories use mode 0700.

### Persistent and temporary storage

Mounts below use `host source → sandbox destination`; `~` means the resolved
host home path.

- Selected repository → same absolute path: writable, with the original host
  working directory preserved.
- Repository's root `.git` → same path: read-only overlay on the project mount.
- `~/.cache/qwen-box/` → sandbox `HOME`: writable home shared across
  launcher executions and repositories.
- `/usr` → the same path: read-only host programs and libraries.
- `/etc/ssl/certs` and `/etc/ca-certificates` → the same paths, when present:
  read-only host CA trust material for TLS verification.
- Other host `/etc` contents are not mounted: read-only access would still
  expose unrelated configuration and potentially secrets. DNS, hosts, and
  user/group files are generated for the sandbox instead.
- `/dev/net/tun` → sandbox `/dev/net/tun` as a writable device bind mount.
- Launcher executable → `/opt/qwen-box`: read-only launcher and health-check.
- Selected host npm cache entry → `/opt/qwen-code`: read-only package and dependencies.
- `/tmp/qwen-box-crun-*/rootfs/` → `/`: a read-only skeleton in the OCI bundle.
- Fresh tmpfs mounts → `/tmp` and `/run`: writable temporary storage,
  discarded with the container.
- The launcher removes the OCI bundle on exit, errors, or handled
  cancellation after the container is removed. A crash or `SIGKILL` can
  leave the bundle behind.

### Model configuration example

Configure an Ollama model in the sandbox's `~/.qwen/settings.json`:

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
provider requiring a real API key, Qwen can load it from the sandbox's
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
| `main.go` | CLI entry point, launcher flags, localnet resolution, command validation, help, signals, and exit status |
| `config.go` | Git repository discovery, state paths, environment |
| `tools/tools.go` | Host executable discovery |
| `crun/crun.go` | OCI bundle, crun commands, and private runtime state |
| `tools/pasta.go` | pasta configuration for the launcher-managed network namespace |
| `tools/npm.go`, `tools/qwen_state.go` | npm installation and Qwen sandbox configuration |
| `firewall/` | nftables destination policy and explicit localnet TCP/UDP exceptions |
| `sandbox.go` | Minimal rootfs and workload selection |
| `sandbox/rootfs/` | Sandbox file generation from embedded templates in `sandbox/rootfs/data/` |
| `supervisor.go` | Namespace setup, pasta and crun lifecycle, and cleanup |
| `check.go` | Native Go sandbox health-check, including Qwen installation and execution |
| `packaging/aur/` | AUR recipe, metadata, and publishing workflow |

The launcher registers version, localnet, and help flags with `pflag`, selects
the optional mode from launcher positional arguments, and passes only arguments
after `--` to Qwen without inspecting them.
The launcher is mounted read-only inside every sandbox for health checks.

## Isolation boundary

crun uses a fresh root filesystem skeleton with mount points, symlinks, and
generated `/etc` files. Host `/usr`, including Node.js and npm, is mounted
read-only. The project and shared sandbox home remain writable. The bundle
creates private user, mount, PID, IPC, and UTS namespaces and inherits the
network namespace prepared by the launcher. qwen-box runs its internal init
mode as PID 1. It starts the workload, forwards signals, and uses containerd’s
Go reaper package to reap orphaned children and collect the workload’s exit status. The workload starts with empty capability
sets and `noNewPrivileges` enabled. It can create a child user namespace with
its own network namespace and map its UID and GID there.

The launcher renders `/etc/hosts` with localhost and endpoint entries,
`/etc/hostname` with `qwen-box`, and minimal `/etc/passwd` and `/etc/group`
entries for `qwen`. The sandbox uses glibc’s default lookup order, checking
`/etc/hosts` first and falling back to the public resolvers in `/etc/resolv.conf`.
The passwd entry and `HOME` use the resolved host home path. `/bin`, `/sbin`,
`/lib`, and `/lib64` are symlinks into the read-only `/usr` mount. Selected host
certificate directories are also mounted read-only.

In `sandbox/rootfs/data/`, `*.empty` creates an empty directory, `*.symlink`
stores an absolute symlink target, and `*.read` and `*.write` declare same-path host bind
mounts with read-only or read-write access. A mount marker containing
`optional` is used only when its host path exists.
The generator renders `*.tmpl` files into the rootfs at their template paths
without the suffix. The rootfs is read-only. Files that need write access or
sit under another mount get their own bind mounts.

crun creates the mount points for `/proc`, `/sys`, `/dev`, `/tmp`, and `/run`
from the OCI configuration. It mounts fresh writable tmpfs filesystems at
`/tmp` and `/run` with `nosuid,nodev`. Those filesystems disappear when the
container is removed.

The outer launcher sends its UID, GID, and original arguments to the
supervisor in a JSON request on FD 3. The supervisor starts in a child user
namespace, parses the arguments, resolves endpoints, and prepares Qwen and the
root filesystem while using the host network. Crun preserves FD 3 for the
container's init request, so standard input and the terminal remain available
to the workload. Both processes use the same `internal` entry point.
Files it creates are owned by the caller on the host. The supervisor holds an
open descriptor for the sandbox network namespace and
keeps the thread that created it alive until the supervisor exits so pasta can
open its proc path.
Short-lived threads open the firewall connection and start crun. The supervisor
commits the firewall rules through that connection and starts pasta from the
host network namespace.

| Process or thread | User namespace | Network namespace |
| --- | --- | --- |
| Original launcher | Host | Host |
| Supervisor control flow | Launcher setup | Host |
| Supervisor thread holding the namespace path open | Launcher setup | Firewalled sandbox |
| Supervisor threads that open the firewall connection and start crun | Launcher setup | Firewalled sandbox |
| Pasta | Launcher setup | Host |
| crun runtime | Launcher setup | Firewalled sandbox |
| Container init and Qwen | Container | Firewalled sandbox |

Pasta opens its outbound sockets in the host network namespace and creates its
TAP in the firewalled namespace identified by the holder thread's proc path.
After pasta writes its PID file, its runner
checks the TAP from a separate thread in that namespace. The runner signals
readiness once the TAP is up and has the expected addresses and default routes
for the IP families pasta configured. The supervisor then starts crun from a
thread in the firewalled namespace and waits for it from the host network namespace.
crun and Qwen share the firewalled network namespace.
The supervisor also enables ping sockets for the workload
GID when `/proc/sys` is writable. For a nested launch, the outer container
provides the starting user and network namespaces labeled “Host” in the table.

crun removes the container when the workload exits. The runner also attempts
forced deletion after cancellation or partial startup. If deletion fails, it
reports and retains the runtime state path for cleanup. Pasta writes stdout and
stderr to a private `pasta.log` in its temporary runtime directory. The runner
removes the directory on normal shutdown. If pasta fails, the runner removes the
PID file and reports the retained log path. The launcher removes its
root filesystem and health-check files after both runners finish. Abrupt
termination such as `SIGKILL` bypasses cleanup.

The project, shared launcher cache, and shared launcher Qwen state are writable. The
project's root `.git` directory or file, selected host Qwen configuration,
`/usr`, and selected system configuration are read-only. Temporary mounts are ephemeral.
Qwen can delete project files and transmit data to allowed internet destinations.
Allowed internet services can relay traffic elsewhere. crun applies the
distribution’s containers-common seccomp profile, filtered for the workload’s
architecture and empty capability sets. The launcher sets no resource quotas.
Remote MCP services have their own scope.

## crun options and OCI bundle

[crun command reference](https://github.com/containers/crun/blob/main/crun.1.md) · [OCI runtime configuration](https://github.com/opencontainers/runtime-spec/blob/main/config.md)

| Option | Why qwen-box sets it |
| --- | --- |
| `--cgroup-manager=disabled` | Starts the container without a delegated cgroup subtree. |
| `--root <bundle>/state` | Gives each run its own mode-0700 state directory, independent of the caller’s runtime environment. |
| `run --bundle <bundle> qwen-box` | Starts the workload from the generated OCI configuration and attaches the supplied streams. The container ID is scoped to the run’s state directory. |
| `delete --force qwen-box` | Removes any container state that remains after the runner has reaped crun. |

The bundle points to the read-only root filesystem and sets the UID and GID
mappings, working directory, namespaces, mounts, and security settings described
above. It sets `process.terminal` when the supplied stdin and stdout are both
terminals. crun runs with an empty environment. The workload receives the
selected environment from the OCI bundle.

The launcher runs pasta separately with these options. [pasta manual](https://man.archlinux.org/man/passt.1.en)

| Option | Why qwen-box sets it |
| --- | --- |
| `--foreground`, `--no-netns-quit` | Let the launcher supervise and stop the pasta process. |
| `--quiet` | Keeps errors in the pasta log and suppresses routine setup messages. |
| `--netns-only`, `--netns <path>`, `--config-net` | Attach and configure the TAP using the namespace holder thread's proc path. |
| `--ns-ifname qwen-tap` | Gives the TAP a known name for the startup check. |
| `--runas 0:0` | Keep the caller’s mapped identity in the setup user namespace. |
| `--pid <pasta-dir>/pasta.pid` | Signals that pasta has initialized and the launcher can check the TAP. |
| `-a 10.0.2.100 -n 24 -g 10.0.2.2`, `-a fd00:2::100 -g fd00:2::2` | Assign fixed guest addresses and gateways so copying a host address into the guest cannot shadow an explicitly allowed host endpoint. |
| `--no-map-gw` | Keeps the guest gateway address from acting as an alias for host loopback services. |
| `--dns none`, `--search none` | Suppress resolver and search-domain advertisements from pasta. |
| `-t none -u none -T none -U none` | Disable automatic TCP and UDP port forwarding in both directions. |

### Workload environment

| Variable | Why qwen-box sets it |
| --- | --- |
| `HOME` | Points programs at the sandbox’s persistent home, mounted at the caller’s home path. |
| `USER=qwen`, `LOGNAME=qwen` | Identify the workload user consistently with the generated passwd entry. |
| `PATH=/usr/bin` | Gives the workload a predictable executable search path through the read-only system mount. |
| `LANG=C.UTF-8` | Gives programs a predictable UTF-8 locale. |
| `TERM` | Preserves the caller’s terminal type and defaults to `xterm-256color` when unset. |
| `TMPDIR=/tmp` | Directs workload temporary files to the container’s writable tmpfs. |
| `OPENAI_BASE_URL`, `OPENAI_API_KEY`, `OPENAI_MODEL` | Forward explicitly configured endpoint, credential, and model values when present in the caller’s environment. |

## Validation

```sh
go test -race ./...
go vet ./...
```

Tests cover policy, project selection, environment filtering, Qwen configuration,
sandbox files, and live crun tests for privilege dropping, mounts, terminal
I/O, exit status, and cancellation. The
`health-check` mode checks actual filesystem/network isolation, writable
project/cache/Qwen state, and Node.js and selected Qwen version execution on a
configured Linux host.

A live integration test creates and removes a rootless container using local test
servers, checks filesystem/privilege isolation, and verifies explicit
IPv4/IPv6 localnet TCP/UDP-port exceptions. It also verifies the preserved
working directory, read-only Git metadata and host settings, writable session
state, isolation of host files, and persistent isolated caches. It
uses a test executable inside the container. Each address-family test needs a
non-loopback address on the host.

```sh
POMPON_CRUN_INTEGRATION=1 go test -run '^TestCrunIntegration$' -v .
```
