# qwen-box

A rootless Linux launcher for Qwen Code.
It runs rootless Podman with an explicitly assembled root filesystem and no
container image. Programs and libraries come from read-only host mounts. Podman
provides process and filesystem isolation. The launcher creates the network
namespace, installs its nftables firewall, and starts pasta before running Podman.

## Arch Linux package

The planned AUR package is `qwen-box-git`. Its recipe is in
[`packaging/aur`](packaging/aur/README.md); it can be submitted after the GitHub
repository is public. It is not published to the AUR yet.

The package builds from source with Go 1.27.3 or later and installs the launcher
at `/usr/bin/qwen-box`. Pacman manages its sandbox dependencies, including
Node.js 22 or later and npm. The launcher prepares Qwen Code with npm before
starting the sandbox. Run as your ordinary user with working rootless Podman
and crun on a Linux kernel with nftables support. The launcher maps the caller’s
UID and GID to 0 in its setup user namespace to satisfy crun and Podman’s
management path. `Podman.Run` requires effective UID 0 in that setup namespace
and reports an error before starting Podman if called with another UID. Podman
maps those IDs back to the caller’s original UID and GID in the workload
namespace, preserving host workspace ownership and running Qwen with all
capabilities dropped. Each map uses a single UID and GID.

The launcher runs rootless Podman with crun and `--cgroups=disabled`.
The launcher owns the temporary root filesystem and health-check files. Pasta
owns a separate temporary directory for its readiness PID file. The Podman
runner creates its own private runtime directory and container store,
independently of the caller's `XDG_RUNTIME_DIR`.
The outer Qwen container starts from the generated root filesystem and needs no image.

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

Before starting the sandbox, the launcher uses `npm exec` to prepare the
selected release in the host's configured npm cache.
Preparation skips package lifecycle scripts and looks up updated tags on every
launch. The launcher mounts only the selected installation read-only at
`/opt/qwen-code` and starts its entry point directly with Node.js.

Tool caches persist in the sandbox's writable home. Downloads are subject to
the egress firewall. The launcher starts Qwen in the project working directory
and forwards its arguments.

### Qwen configuration

Configure the model and endpoint in your normal host `~/.qwen/settings.json`.
For OAuth, sign in from inside qwen-box.

- `HOME` keeps the resolved host home path and is backed by
  `~/.cache/qwen-box`. Sandbox `~/.qwen` lives in that cached home.
- Existing host `~/.qwen/settings.json`, `.env`, `QWEN.md`, `commands/`, `skills/`,
  and `rules/` are mounted read-only at the same paths inside sandbox `.qwen`.
  Edit these inputs on the host. Configuration entries must not be symlinks.
- Qwen creates its OAuth credentials inside the sandbox when you sign in or
  authorize an MCP server. Sessions, credentials, and other Qwen state persist in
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
- `~/.cache/qwen-box/` → sandbox `HOME`: writable home shared across
  launcher executions and repositories.
- Selected host `~/.qwen/` configuration entries → the same paths inside
  sandbox `.qwen`: read-only overlays on the writable launcher state.
- `/usr` → the same path: read-only host programs and libraries.
- `/etc/ssl/certs` and `/etc/ca-certificates` → the same paths, when present:
  read-only host CA trust material for TLS verification.
- Other host `/etc` contents are not mounted: read-only access would still
  expose unrelated configuration and potentially secrets. DNS, hosts, and
  user/group files are generated for the sandbox instead.
- `/dev/net/tun` → sandbox `/dev/net/tun` via Podman’s device option.
- Launcher executable → `/opt/qwen-box`: read-only launcher and health-check.
- Selected host npm cache entry → `/opt/qwen-code`: read-only package and dependencies.
- `/tmp/qwen-box-run-*/rootfs/` → `/`: a read-only skeleton for one launch.
- Fresh Podman tmpfs mounts → `/tmp` and `/run`: writable temporary storage,
  discarded with the container.
- The launcher removes `/tmp/qwen-box-run-*` on normal exit, errors, or
  handled cancellation. A crash or `SIGKILL` can leave it behind.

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
| `main.go` | CLI entry point, launcher flags, localnet resolution, command validation, help, signals, and exit status |
| `config.go` | Git repository discovery, state paths, environment |
| `tools/tools.go` | Host executable discovery |
| `tools/podman.go` | Podman commands, bind mounts, and private runtime storage |
| `tools/pasta.go` | pasta configuration for the launcher-managed network namespace |
| `tools/npm.go`, `tools/qwen_state.go` | npm installation and Qwen sandbox configuration |
| `firewall.go` | nftables destination policy and explicit localnet TCP/UDP exceptions |
| `sandbox.go` | Minimal rootfs and workload selection |
| `filegen/` | Sandbox file generation from embedded templates in `filegen/data/` |
| `supervisor.go` | Namespace setup, pasta and Podman lifecycle, and cleanup |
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

The setup process creates the sandbox network namespace and installs nftables
rules on a thread in that namespace. The launcher starts pasta from the host
network namespace and waits for its TAP setup. It then starts Podman from the
firewalled network namespace and runs Qwen as the container’s workload.
The setup process also enables ping sockets for the workload GID when
`/proc/sys` is writable.

The Podman runner removes the container before deleting its runtime directory.
If removal fails, it reports and retains the store path for cleanup. Pasta's
runner removes its directory after reaping the relay. The launcher removes its
root filesystem and health-check files after both runners finish. Abrupt
termination such as `SIGKILL` bypasses cleanup.

The project, shared launcher cache, and shared launcher Qwen state are writable. The
project's root `.git` directory or file, selected host Qwen configuration,
`/usr`, and selected system configuration are read-only. Temporary mounts are ephemeral.
Qwen can delete project files and transmit data to allowed internet destinations.
Allowed internet services can relay traffic elsewhere. Podman applies its
standard seccomp profile; the launcher sets no resource quotas. Remote MCP
services have their own scope.

## Podman options and environment

The launcher passes these global options to every Podman command in a run.
This keeps workload startup and cleanup in the same local Podman store. [Podman global options](https://docs.podman.io/en/latest/markdown/podman.1.html)

| Option | Why qwen-box sets it |
| --- | --- |
| `--remote=false` | Forces the local engine so it can inherit the launcher’s prepared network namespace. |
| `--runtime=crun` | Selects the runtime used for rootless execution with container cgroups disabled. |
| `--cgroup-manager=cgroupfs` | Keeps Podman’s cgroup manager independent of a systemd user session. |
| `--storage-driver=vfs` | Uses a predictable storage driver without requiring overlay mounts for launcher bookkeeping. |
| `--root <podman-dir>/storage` | Keeps Podman’s database and OCI container configuration in its private directory, even when the container uses an external rootfs. |
| `--runroot <podman-dir>/runroot` | Keeps temporary storage state such as mount bookkeeping and PID files in that same directory. |
| `--tmpdir <podman-dir>/libpod/tmp` | Gives Libpod a private directory for its runtime files. |

These environment overrides apply to the launcher’s Podman processes.

| Variable | Why qwen-box sets it |
| --- | --- |
| `XDG_RUNTIME_DIR=<podman-dir>` | Keeps rootless runtime files that Podman derives from this variable in its private directory. |
| `TMPDIR=<podman-dir>` | Keeps Podman’s general temporary files with the rest of its run state. |
| `PODMAN_NO_PAUSE_PROCESS=1` | Avoids keeping a rootless pause process alive after the launcher removes the run directory. |
| `CONTAINERS_STORAGE_CONF=/dev/null` | Prevents the host storage configuration from adding other stores to the explicitly configured launcher storage. |
| `_CONTAINERS_USERNS_CONFIGURED=done` | Tells Podman that the launcher has already established its management user namespace. |
| `_CONTAINERS_ROOTLESS_UID`, `_CONTAINERS_ROOTLESS_GID` | Give Podman the caller’s original IDs for its rootless runtime bookkeeping. |

### Container creation

`podman run` starts Qwen after the launcher has configured the firewall and TAP. [Podman run options](https://docs.podman.io/en/latest/markdown/podman-run.1.html)

| Option | Why qwen-box sets it |
| --- | --- |
| `--rm` | Lets Podman remove the container when its main process exits. |
| `--name <generated-name>` | Gives workload startup and cleanup the same unique container identifier. |
| `--rootfs` | Uses the generated root filesystem directly, with no container image. |
| `--read-only` | Protects the root filesystem while explicit writable mounts supply the home, workspace, and temporary directories. |
| `--cgroups=disabled` | Starts the container without creating a per-container cgroup, so startup needs no delegated cgroup subtree. |
| `--cap-drop=all` | Starts the workload with an empty capability set, including no network administration capability. |
| `--security-opt=no-new-privileges` | Prevents executables from gaining privileges through set-user-ID bits or file capabilities. |
| `--security-opt=label=disable` | Disables SELinux label separation for this container so it can use the existing host bind mounts without relabeling them. |
| `--uidmap=<uid>:0:1`, `--gidmap=<gid>:0:1`, `--user=<uid>:<gid>` | Reverse the setup mapping so crun can manage the container as namespace UID 0 while the workload runs as the original caller. |
| `--pid=private`, `--ipc=private`, `--uts=private` | Isolate the container’s process IDs, IPC, and hostname from the host. |
| `--network=host` | Inherits the pre-created network namespace from the Podman process. |
| `--device=/dev/net/tun:/dev/net/tun:rw` | Gives nested rootless networking access to the TUN device subject to namespace capability checks. |
| `--no-hosts` | Preserves the launcher’s generated `/etc/hosts` and suppresses Podman’s automatic host entries. |
| `--no-hostname` | Preserves the launcher’s generated `/etc/hostname`. |
| `--dns=none` | Preserves the launcher’s generated `/etc/resolv.conf`. |
| `--http-proxy=false` | Prevents Podman from implicitly forwarding the host’s proxy environment. |
| `--log-driver=none` | Disables a separate Podman container log. The supervisor attaches Qwen’s output to the caller. |
| `--init` | Runs an init process to forward signals and reap orphaned child processes. |
| `--tmpfs=/tmp:rw,nosuid,nodev`, `--tmpfs=/run:rw,nosuid,nodev` | Supplies writable per-container scratch space and disables set-ID and device use on those mounts. |
| `--workdir <workspace-directory>` | Starts the workload in the same project subdirectory from which the launcher was invoked. |
| `--mount type=bind,src=…,dst=…` | Exposes each selected file or directory at its intended path. The launcher adds `ro=true` to inputs the workload must leave read-only. |
| `--env NAME=value` | Supplies only the launcher-selected values listed below. |
| `--interactive` | Makes the caller’s stdin available to the workload, including when input is piped. |
| `--tty` | Allocates a terminal when the caller’s stdin and stdout are both terminals. |
| `--` | Ends option parsing before the rootfs path and workload command. |

The launcher runs pasta separately with these options. [pasta manual](https://man.archlinux.org/man/passt.1.en)

| Option | Why qwen-box sets it |
| --- | --- |
| `--foreground`, `--no-netns-quit` | Let the launcher supervise and stop the pasta process. |
| `--quiet` | Prints pasta errors while suppressing routine setup messages. |
| `--netns-only`, `--netns <path>`, `--config-net` | Attach and configure the TAP in the launcher’s existing network namespace. |
| `--runas 0:0` | Keep the caller’s mapped identity in the setup user namespace. |
| `--pid <pasta-dir>/pasta.pid` | Signals that setup finished before the launcher starts Podman. |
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

### Supervisor commands

| Command option | Why qwen-box sets it |
| --- | --- |
| `rm --force` | Stops and removes a container that is still running at cleanup. |
| `rm --ignore` | Lets cleanup succeed if the container was already removed or startup failed before creating it. |
| `rm --time 3` | Gives the container up to three seconds to stop before Podman forcibly terminates it. |

[Podman rm options](https://docs.podman.io/en/latest/markdown/podman-rm.1.html)

## Validation

```sh
go test -race ./...
go vet ./...
```

Tests cover policy, project selection, environment filtering, Qwen configuration,
sandbox files, and Podman exit status and cancellation handling. The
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
POMPON_PODMAN_INTEGRATION=1 go test -run '^TestPodmanIntegration$' -v .
```
