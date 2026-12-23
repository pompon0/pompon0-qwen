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
The outer Qwen container starts from a generated root filesystem and needs no image.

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
| `main.go` | CLI entry point, launcher flags, command validation, help, signals, and exit status |
| `config.go` | Git repository discovery, state paths, environment |
| `network.go` | Explicit localnet parsing and DNS resolution |
| `tools/tools.go` | Host executable discovery |
| `tools/podman.go` | Podman commands, bind mounts, and private runtime storage |
| `tools/qwen.go`, `tools/qwen_state.go` | Qwen version selection, npm commands, and sandbox configuration |
| `policy.go` | nftables destination policy and explicit localnet TCP/UDP exceptions |
| `sandbox.go` | Minimal rootfs and workload selection |
| `filegen/` | Sandbox file generation from embedded templates in `filegen/data/` |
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

## Podman options and environment

The launcher passes these global options to every Podman command in a run.
This keeps startup, firewall setup, workload execution, and cleanup in the
same local Podman instance. [Podman global options](https://docs.podman.io/en/latest/markdown/podman.1.html)

| Option | Why qwen-box sets it |
| --- | --- |
| `--remote=false` | Forces the local engine so PID inspection and namespace setup refer to this machine. |
| `--runtime=crun` | Selects the runtime used for rootless execution with container cgroups disabled. |
| `--cgroup-manager=cgroupfs` | Keeps Podman’s cgroup manager independent of a systemd user session. |
| `--storage-driver=vfs` | Uses a predictable storage driver without requiring overlay mounts for launcher bookkeeping. |
| `--root <run-dir>/podman/storage` | Keeps Podman’s database and OCI container configuration in the per-run directory, even when the container uses an external rootfs. |
| `--runroot <run-dir>/podman/runroot` | Keeps temporary storage state such as mount bookkeeping and PID files in that same run directory. |
| `--tmpdir <run-dir>/podman/libpod/tmp` | Gives Libpod a private directory for its runtime files. |

These environment overrides apply to the launcher’s Podman processes.

| Variable | Why qwen-box sets it |
| --- | --- |
| `XDG_RUNTIME_DIR=<run-dir>/podman` | Keeps rootless runtime files that Podman derives from this variable in the per-run directory. |
| `TMPDIR=<run-dir>/podman` | Keeps Podman’s general temporary files with the rest of the run state. |
| `PODMAN_NO_PAUSE_PROCESS=1` | Avoids keeping a rootless pause process alive after the launcher removes the run directory. |
| `CONTAINERS_STORAGE_CONF=/dev/null` | Prevents the host storage configuration from adding other stores to the explicitly configured launcher storage. |

### Container creation

`podman run` starts the idle container that will receive the firewall and then run
Qwen. [Podman run options](https://docs.podman.io/en/latest/markdown/podman-run.1.html)

| Option | Why qwen-box sets it |
| --- | --- |
| `--detach` | Returns control to the supervisor while the idle process keeps the container alive for firewall setup. |
| `--rm` | Lets Podman remove the container when its main process exits. |
| `--name <generated-name>` | Gives inspection, workload execution, and cleanup the same unique container identifier. |
| `--rootfs` | Uses the generated root filesystem directly, with no container image. |
| `--read-only` | Protects the root filesystem while explicit writable mounts supply the home, workspace, and temporary directories. |
| `--cgroups=disabled` | Starts the container without creating a per-container cgroup, so startup needs no delegated cgroup subtree. |
| `--cap-drop=all` | Starts the workload with an empty capability set, including no network administration capability. |
| `--security-opt=no-new-privileges` | Prevents executables from gaining privileges through set-user-ID bits or file capabilities. |
| `--security-opt=label=disable` | Disables SELinux label separation for this container so it can use the existing host bind mounts without relabeling them. |
| `--userns=keep-id` | Preserves the caller’s UID and GID for workspace access and single-ID mappings in child user namespaces. |
| `--pid=private`, `--ipc=private`, `--uts=private` | Isolate the container’s process IDs, IPC, and hostname from the host. |
| `--sysctl=net.ipv4.ping_group_range=<gid> <gid>` | Gives the mapped group access to ping sockets without adding a capability to the workload. |
| `--network=pasta:…` | Connects the private network namespace through rootless pasta. The options below fix the guest addressing and mappings. |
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
| `--` | Ends option parsing before the rootfs path and the idle `sleep infinity` command. |

Podman passes the following options through to pasta. [Podman networking options](https://docs.podman.io/en/latest/markdown/podman-run.1.html#network-mode-net) · [pasta manual](https://man.archlinux.org/man/passt.1.en)

| Option | Why qwen-box sets it |
| --- | --- |
| `-a 10.0.2.100 -n 24 -g 10.0.2.2`, `-a fd00:2::100 -g fd00:2::2` | Assign fixed guest addresses and gateways so copying a host address into the guest cannot shadow an explicitly allowed host endpoint. |
| `--no-map-gw` | Keeps the guest gateway address from acting as an alias for host loopback services. |
| `--dns-forward 10.0.2.100`, `--map-guest-addr fd00:2::100` | Replace Podman’s automatic DNS-forwarding and host-alias addresses with addresses that route locally inside the guest. The launcher supplies its own resolver and hosts files. |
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
| `info --format '{{.Host.Security.Rootless}}'` | Asks for the rootless status alone so the launcher can check it before starting the container. |
| `inspect --format '{{.State.Pid}}'` | Reads the running container’s PID so the firewall helper can open its network namespace. |
| `exec --interactive` | Makes the caller’s stdin available to the workload, including when input is piped. |
| `exec --tty` | Allocates a terminal only when the caller’s stdin and stdout are both terminals. |
| `rm --force` | Stops and removes a container that is still running at cleanup. |
| `rm --ignore` | Lets cleanup succeed if the container was already removed or startup failed before creating it. |
| `rm --time 3` | Gives the container up to three seconds to stop before Podman forcibly terminates it. |

[Podman exec options](https://docs.podman.io/en/latest/markdown/podman-exec.1.html) · [Podman rm options](https://docs.podman.io/en/latest/markdown/podman-rm.1.html)

## Validation

```sh
go test -race ./...
go vet ./...
```

Tests cover policy, project selection, environment filtering, Qwen configuration,
sandbox plans, and Podman startup/failure/cancellation handling. The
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
