# code-box

A rootless Linux launcher for Qwen Code, Claude Code, and OpenAI Codex.
It runs crun directly with an OCI bundle and a generated root filesystem.
Programs and libraries come from read-only host mounts. The launcher creates the
network namespace. When network access is requested, it installs an nftables
firewall and starts pasta before running crun.

## Build from a checkout

Run `go build -o code-box .` to build the executable and `go test ./...` to
run the tests. The public command and internal modes all use this executable.

## Arch Linux package

The planned AUR package is `code-box-git`. Its recipe is in
[`packaging/aur`](packaging/aur/README.md); it can be submitted after the GitHub
repository is public. It is not published to the AUR yet.

The package builds from source with Go 1.27.3 or later and installs the launcher
at `/usr/bin/code-box`. Pacman manages its sandbox dependencies, including
crun 1.32 or later, Node.js 22 or later, and npm. Crun 1.32 fixes interactive
terminal line endings. The launcher prepares the selected harness with npm before
starting the sandbox. Run as your ordinary user on a Linux kernel with user
namespaces, nftables, `openat2`, recursive read-only bind mounts, the procfs
`pidns=` option, and support for opening `pid_for_children` before PID 1 starts. The launcher
maps the caller’s UID and GID to 0 in the setup user namespace because crun’s management
path requires namespace root. `CrunConfig.Run` reports an error for any other effective
UID. The OCI bundle maps those IDs back to the caller’s original UID and GID in
the workload namespace, preserving host workspace ownership. Each map uses a
single UID and GID.

crun inherits the caller's cgroup membership and keeps the OCI bundle and runtime state in a
private temporary directory. The launcher owns the root filesystem and
health-check files. Pasta owns its readiness PID file in a separate directory.

Rootless pasta needs access to `/dev/net/tun`. When available, the OCI bundle
bind mounts the device into sandboxes for nested networking, including offline
sandboxes. The device lets a nested run create a TAP in its own network
namespace and does not connect the outer sandbox to the host network. Access is
subject to the kernel’s namespace capability checks.

Pasta reads and writes Ethernet frames through a TAP interface inside the
sandbox. On the host side it opens ordinary TCP and UDP sockets and relays
traffic in userspace. A TCP connection from the sandbox therefore has a
separate host-side handshake. A veth pair would carry packets directly between
the two network namespaces in the kernel, preserving the end-to-end TCP
connection. [Pasta architecture](https://passt.top/passt/about/#pasta)

## Run in a Git repository

```sh
cd /path/to/project
code-box work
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

* `code-box [options] SANDBOX` runs startup checks and launches the configured harness in a named sandbox.
* `code-box --dryrun SANDBOX` runs the same checks and exits before starting an interactive session.
* `code-box --help` prints help without starting the sandbox.
* `--harness-version VERSION` selects a published npm version or dist-tag.

Define your sandboxes in `~/.config/code-box/settings.yaml`.

```yaml
sandboxes:
  - name: local
    harness: qwen-code
    network: ["ollama.lan:11434"]
    protocol: openai-chat-completions
    url: http://ollama.lan:11434/v1
    model: qwen3:8b
  - name: claude
    harness: claude-code
    network: ["api.anthropic.com:443"]
    protocol: anthropic-messages
    url: https://api.anthropic.com
    apiKey: your-anthropic-api-key
  - name: openai
    harness: codex
    network: ["api.openai.com:443"]
    protocol: openai-responses
    url: https://api.openai.com/v1
    model: your-codex-model-id
    apiKey: your-openai-api-key
```

The `harness` field accepts `qwen-code` (the default), `claude-code`, or `codex`. Each
sandbox has its own writable home at `~/.cache/code-box/<sandbox name>` by
default. Set `home` to reuse an existing sandbox home. Relative paths start
at the launcher's working directory and `~/` starts at the host home. Symlinks
are resolved when settings load. Quote sandbox names and values that look like
YAML booleans or numbers, such as `"on"` or `"001"`.

When upgrading from the previous tool name, move your settings to the new
default path. Set `home` to the old sandbox's backing directory if you want to
keep its state and caches.

### Harness version and installation

The default version is `latest`. Use `--harness-version` to select a specific
release or npm dist-tag for the configured harness.

```sh
code-box local
code-box --harness-version 2.1.358 --dryrun claude
```

The launcher prepares the release in the host npm exec cache with lifecycle
scripts disabled. It mounts the installation read-only at
`/opt/code-box-harness`. Qwen Code and Codex start with Node.js. Codex's npm
wrapper starts the native CLI. Recent Claude Code releases start the Linux
executable from their npm platform dependency.
The harness starts in the project working directory. Its state, including
`~/.qwen`, `~/.claude`, or `~/.codex`, stays in the sandbox home.

### Endpoint and model settings

Set `protocol` to the API served by the endpoint and `url` to its base URL.
Code Box validates whether the selected harness can use that protocol when
it loads the settings. When migrating from a protocol-specific URL field,
move its value to `url` and set `protocol` to the corresponding value below.

| `protocol` | API routes relative to the base | Harnesses supported by Code Box |
| --- | --- | --- |
| `openai-chat-completions` | `/models`, `/chat/completions` | Qwen Code |
| `openai-responses` | `/models`, `/responses` | Qwen Code, Codex |
| `anthropic-messages` | `/v1/models`, `/v1/messages` | Qwen Code, Claude Code |

Qwen Code needs a release that accepts `--auth-type openai-responses` for
Responses. Code Box's Responses and Anthropic Messages configurations were
verified with Qwen Code 0.36.0.

OpenAI bases typically end in `/v1`. Code Box removes a trailing `/v1` from
Anthropic bases before appending the protocol routes. The OpenAI APIs use
bearer authentication. Anthropic Messages uses `x-api-key` for
`api.anthropic.com` and bearer authentication for custom gateways. When
`apiKey` is omitted or empty, model discovery sends no API credential.
Codex leaves the provider credential unset. Qwen Code and Claude Code
receive the placeholder `missing` for inference, so a keyless endpoint
used with them must accept that placeholder. Each query parameter in a
Codex endpoint may appear once.

The endpoint must be reachable under the sandbox's `network` policy and
provide a model list. Code Box checks the configured `model` against the list
or selects the first listed ID when `model` is omitted. Claude Code can still
show its own first-run or sign-in UI. Codex uses the configured API key with
a custom provider. Code Box disables harness tool approvals and shell
sandboxing for all three harnesses. The container supplies filesystem and
network isolation.
[Qwen authentication documentation](https://qwenlm.github.io/qwen-code-docs/en/users/configuration/auth/) ·
[Claude Code gateway documentation](https://code.claude.com/docs/en/llm-gateway-connect) ·
[Codex configuration reference](https://developers.openai.com/codex/config-reference)

### Persistent and temporary storage

Mounts below use `host source → sandbox destination`; `~` means the resolved
host home path.

- Selected repository → same absolute path: writable, with the original host
  working directory preserved.
- Repository's root `.git` → same path: read-only overlay on the project mount.
- The selected sandbox’s configured home → sandbox `HOME`: writable state
  and caches shared by runs of that sandbox.
- `/usr` → the same path: read-only host programs and libraries.
- `/etc/ssl/certs` and `/etc/ca-certificates` → the same paths, when present:
  read-only host CA trust material for TLS verification.
- The launcher generates DNS, hosts, and user/group files inside the temporary
  rootfs.
- `/dev/net/tun` → sandbox `/dev/net/tun` as a writable device bind mount when present.
- Public executable → `/opt/code-box`: read-only entry point for nested runs.
- Selected host npm cache entry → `/opt/code-box-harness`: read-only package and dependencies.
- `/tmp/code-box-crun-*/rootfs/` → `/`: a read-only skeleton in the OCI bundle.
- Fresh tmpfs mounts → `/tmp` and `/run`: writable temporary storage,
  discarded with the container.
- The launcher removes the OCI bundle on exit, errors, or handled
  cancellation after the container is removed. A crash or `SIGKILL` can
  leave the bundle behind.

### Network access

| `network` in settings.yaml | Sandbox network access |
| --- | --- |
| Omitted or `[]` | A private network namespace with working localhost and no connection to the host network. |
| `[public]` | Public destinations over IPv4 and IPv6. |
| `[private]` | Destinations in the fixed local and special-use ranges over IPv4 and IPv6. |
| `["host:port"]` | Only the specified TCP and UDP endpoint. |
| `[public, "host:port"]` or `[private, "host:port"]` | The selected address class plus the specified endpoint. |
| `[all]` or `[public, private]` | Any outbound destination reachable through pasta. The sandbox still has its own network namespace, and its firewall still filters incoming and forwarded traffic. |

List destinations as YAML strings. `all` includes both address classes.
Use a numeric nonzero port and put IPv6 literals in brackets, as in
`["ollama.lan:11434", "[fd12::50]:8000"]`. Harness settings and arguments after
`--` cannot grant network access.

The host resolves listed names before launch, adds their addresses to the
sandbox's `/etc/hosts`, and allows each address on the specified TCP and UDP
port. Lookup failure aborts startup. Connected sandboxes use Cloudflare DNS as a
best-effort fallback for other names, subject to the same egress rules. Relaunch
to refresh a resolved endpoint. The launcher can still download the selected
harness release on the host before starting any sandbox.

The firewall classifies fixed local and special-use ranges as private,
including their equivalents under the well-known NAT64 prefix. Publicly
routable addresses remain public even when assigned to a host or LAN
interface. Loopback connections stay within the sandbox.

## Code layout

| File | Responsibility |
| --- | --- |
| `main.go` | CLI entry point, launcher flags, endpoint resolution, command validation, help, signals, and exit status |
| `settings.go` | Named sandbox settings and persistent home paths |
| `host/config.go` | Host home and Git repository discovery |
| `tools/tools.go` | Host executable discovery |
| `crun/crun.go` | OCI bundle, crun commands, and private runtime state |
| `tools/pasta.go` | pasta configuration for the launcher-managed network namespace |
| `tools/npm.go`, `harness.go`, `harness_state.go` | npm installation and writable harness state |
| `firewall/` | nftables destination policy and explicit TCP/UDP exceptions |
| `sandbox.go` | Minimal rootfs and workload selection |
| `sandbox/rootfs/` | Sandbox file generation from embedded templates in `sandbox/rootfs/data/` |
| `supervisor.go` | Namespace setup, pasta and crun lifecycle, and cleanup |
| `check.go` | Native Go sandbox health-check, including harness installation and execution |
| `packaging/aur/` | AUR recipe, metadata, and publishing workflow |

The launcher registers its flags with `pflag` and uses the sole positional
argument as the sandbox name.
The public `code-box` executable is mounted read-only inside every sandbox
for nested runs.

## Isolation boundary

crun uses a fresh root filesystem skeleton with mount points, symlinks, and
generated `/etc` files. Host `/usr`, including Node.js and npm, is mounted
read-only. The project and shared sandbox home remain writable. The bundle
creates private user, mount, PID, IPC, UTS, and cgroup namespaces and inherits the
network namespace prepared by the launcher. It mounts the cgroup hierarchy read-only
with the inherited cgroup as its root. crun runs code-box in container-init
mode as PID 1. Init starts the workload, forwards signals, and uses containerd’s
Go reaper package to reap orphaned children and collect the workload’s exit
status. Init sends that status in its reply, and the host command uses it as
its own exit status. The workload starts with empty capability
sets and `noNewPrivileges` enabled. It can create a child user namespace with
its own network namespace and map its UID and GID there.

The launcher renders `/etc/hosts` with localhost and endpoint entries,
`/etc/hostname` with `code-box`, and minimal `/etc/passwd` and `/etc/group`
entries named after the caller’s host account. The sandbox uses glibc’s default lookup order, checking
`/etc/hosts` first. Connected runs get public fallback resolvers in
`/etc/resolv.conf`.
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

crun installs the prepared `/proc` tree and mounts `/sys`, `/dev`, `/tmp`, and
`/run` from the OCI configuration. It mounts fresh writable tmpfs filesystems at
`/tmp` and `/run` with `nosuid,nodev`. Those filesystems disappear when the
container is removed.

Each launcher creates an empty child PID namespace. The outermost launcher
prepares its own procfs directly and serves nested launchers through a Unix
socket bind mounted at `/.code-box-proc.sock` in each container. A nested
launcher sends its namespace descriptor to the broker. The broker checks that
the namespace is a direct child of the caller's PID namespace and belongs to
the caller's user namespace. Both paths use the same procfs setup. It mounts
native procfs for the child, applies the proc masks, and covers the original
`/proc/sys` with an empty read-only mount. A short-lived worker in a new user
and mount namespace clones the tree with the masks locked in place.
The launcher passes the staging path in the worker's JSON request and
receives the mount descriptor over the same Unix socket connection.

Code Box deliberately leaves `/proc/stat` readable for now so software that
parses it continues to work. In particular, Node.js can abort in `os.cpus()`
when the file is empty. The file exposes host-wide CPU times, including per-core
times, along with interrupt counts, context switches, forks, boot time, and
counts of runnable or I/O-blocked tasks. Repeated reads can reveal changes in
host activity.

The outermost launcher prepares a sysctl tree with `/proc/sys/net` and read-only
`/proc/sys/kernel/cap_last_cap`. Each nested launcher reuses its container's
existing sysctl tree. The launcher recursively binds that tree over the
broker's empty mount before starting crun. Crun joins the child PID namespace
and starts container init as PID 1. This keeps procfs magic links working at
their usual paths.

The public command sends its UID, GID, and original arguments to the setup
launcher in a JSON request. The launcher starts in a child user
namespace, parses the arguments, resolves endpoints, and prepares the harness and the
root filesystem while using the host network. It passes the selected sandbox
configuration and resolved firewall policy to container init. Init
runs the checks and builds the harness command, with standard input and the
terminal available to the workload. The parent passes an abstract Unix socket
to the child, normally on FD 3. It sets `CODE_BOX_SOCKET_FD` to the socket
descriptor. The parent starts listening before launch, so connections can queue
while the child starts. The child clears the variable and handles concurrent
requests. When the parent finishes, it cancels the command's
context, which sends SIGTERM. Each request names the handler by its Go package
import path and type name.
Both the request and reply send a one-byte marker with any associated file
descriptors via `SCM_RIGHTS`, followed by a JSON value on the Unix stream.
The procfs broker uses the same protocol over its named socket.
Files the launcher creates are owned by the caller on the host. It holds an
open descriptor for the sandbox network namespace and
keeps the thread that created it alive until the supervisor exits so pasta can
open its proc path.
Short-lived threads open the firewall connection and start crun. The supervisor
commits the firewall rules through that connection and starts pasta from the
host network namespace when connected. Offline runs bring up only loopback
and start crun directly in the detached namespace.

| Process or thread | User namespace | Network namespace |
| --- | --- | --- |
| Original launcher | Host | Host |
| Supervisor control flow | Launcher setup | Host |
| Supervisor thread holding the namespace path open | Launcher setup | Firewalled sandbox |
| Supervisor threads that open the firewall connection and start crun | Launcher setup | Firewalled sandbox |
| Pasta | Launcher setup | Host |
| crun runtime | Launcher setup | Firewalled sandbox |
| Container init and the harness | Container | Firewalled sandbox |

For connected runs, pasta opens its outbound sockets in the host network namespace and creates its
TAP in the firewalled namespace identified by the holder thread's proc path.
After pasta writes its PID file, its runner
checks the TAP from a separate thread in that namespace. The runner signals
readiness once the TAP is up and has the expected addresses and default routes
for the IP families pasta configured. The supervisor then starts crun from a
thread in the firewalled namespace and waits for it from the host network namespace.
crun and the harness share the firewalled network namespace.
New network namespaces enable unprivileged ping sockets for their mapped
GIDs through `/proc/sys/net`, whose settings follow the calling thread's
network namespace. For a nested launch, the outer container
provides the starting user and network namespaces labeled “Host” in the table.

crun removes the container when the workload exits. The runner also attempts
forced deletion after cancellation or partial startup. If deletion fails, it
reports and retains the runtime state path for cleanup. Pasta writes stdout and
stderr to a private `pasta.log` in its temporary runtime directory. The runner
removes the directory on normal shutdown. If pasta fails, the runner removes the
PID file and reports the retained log path. The launcher removes its
root filesystem and health-check files after both runners finish. Abrupt
termination such as `SIGKILL` bypasses cleanup.

The project and the selected sandbox’s persistent home are writable. The
project’s root `.git` directory or file and `/usr` are read-only. Temporary
mounts are ephemeral.
The harness can delete project files and transmit data to allowed internet destinations.
Allowed internet services can relay traffic elsewhere. crun applies the
distribution’s containers-common seccomp profile, filtered for the workload’s
architecture and empty capability sets. The launcher sets no resource quotas.
Remote MCP services have their own scope.

## crun options and OCI bundle

[crun command reference](https://github.com/containers/crun/blob/main/crun.1.md) · [OCI runtime configuration](https://github.com/opencontainers/runtime-spec/blob/main/config.md)

| Option | Why code-box sets it |
| --- | --- |
| `--cgroup-manager=disabled` | Starts the container without a delegated cgroup subtree. |
| `--root <bundle>/state` | Gives each run its own mode-0700 state directory, independent of the caller’s runtime environment. |
| `run --bundle <bundle> code-box` | Starts the workload from the generated OCI configuration and attaches the supplied streams. The container ID is scoped to the run’s state directory. |
| `delete --force code-box` | Removes any container state that remains after the runner has reaped crun. |

The bundle points to the read-only root filesystem and sets the UID and GID
mappings, working directory, namespaces, mounts, and security settings described
above.

crun runs with an empty environment. The workload receives its environment from
the OCI bundle.

The launcher runs pasta separately with these options. [pasta manual](https://man.archlinux.org/man/passt.1.en)

| Option | Why code-box sets it |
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

| Variable | Why code-box sets it |
| --- | --- |
| `HOME` | Points programs at the sandbox’s persistent home, mounted at the caller’s home path. |
| `USER`, `LOGNAME` | Use the caller’s host username, matching the generated passwd entry. |
| `PATH=/usr/bin` | Gives the workload a predictable executable search path through the read-only system mount. |
| `LANG=C.UTF-8` | Gives programs a predictable UTF-8 locale. |
| `TERM` | Preserves the caller’s terminal type and defaults to `xterm-256color` when unset. |
| `TMPDIR=/tmp` | Directs workload temporary files to the container’s writable tmpfs. |

## Terminal I/O and file descriptors

An open FD gives access to its resource even when its path is hidden by the
sandbox. A host terminal FD would let the workload read from the host input
queue and change settings such as echo and raw mode. Those changes could affect
the shell after the harness exits. Code Box keeps the host terminal FDs outside the
container and relays terminal bytes through two separate PTYs. Output bytes,
including escape sequences, still reach the host terminal.

```text
host TTY <-> launcher relay <-> launcher PTY <-> init relay <-> workload PTY
```

The launcher identifies which of FDs 0, 1, and 2 are terminals and requires
those FDs to refer to the same terminal. It allocates the first PTY on the
host’s existing `/dev/pts`, adding another visible terminal device. Host
processes with permission to open that slave can read forwarded input or write
to the relay output. crun passes the first slave in the terminal
slots with OCI terminal allocation disabled. Init discovers those slots from
the inherited FDs, so no console socket or terminal-slot metadata is needed.
It allocates the second PTY on the container’s private
`/dev/pts` and uses its slave for the workload’s terminal slots and controlling
terminal. Programs can therefore open `/dev/tty` and find the slave in their
own `/dev/pts`.
Each hop uses one bidirectional PTY even when only some standard streams are
terminals. `Terminal.WithRelay` gives the child callback its effective stdio
after the relay sets the initial size. The relay propagates later
`SIGWINCH` updates. The launcher PTY carries raw
bytes. The workload PTY
leaves newline conversion to the host terminal so output is processed once.
Init preflight writes to the launcher PTY. A dry run uses the same standard
descriptors and prepares both PTYs when needed, then skips starting the workload.

Redirected regular files, pipes, FIFOs, and `/dev/null` pass through directly.
That gives the workload the access the caller supplied, including the shared
status flags and file offset where applicable. crun’s launcher validates every
descriptor it passes, including explicitly preserved FDs above stderr.
Terminals are restricted to standard I/O. Other descriptor types, including
sockets and PTY masters, are rejected pending security review. Code Box marks
inherited FDs above stderr close-on-exec at startup. Init receives its
configuration over the connection it accepts from the inherited listener. Preflight
checks that the container’s `/dev/pts` has a different filesystem device ID
from the host’s and that no terminal appears above stderr.

### Relay handles and shutdown

Each relay opens `/dev/ptmx` read-write and nonblocking in its own mount
namespace. Opening that device
allocates a new pair, even through `/proc/self/fd/N`. `WithRelay` copies the
initial size, then opens and configures the slave before starting the copy
tasks. It uses `TIOCGPTPEER` to open the slave as a blocking file without a
path and closes it after the child callback returns.
[Linux PTY ioctls](https://man7.org/linux/man-pages/man2/TIOCPKT.2const.html)
Raw terminal mode controls how bytes are processed, independently of
`O_NONBLOCK`. [Linux `pts(4)`](https://man7.org/linux/man-pages/man4/pts.4.html) · [Linux `termios(3)`](https://man7.org/linux/man-pages/man3/termios.3.html)

The relay reopens the upstream terminal through `/proc/self/fd/N` as one
read-write, nonblocking handle. That gives it a separate open file description
while preserving the flags on the caller’s original FD. A duplicated FD would
share the caller’s status flags. Go’s `os.File.Fd()` can switch a Go-managed
file to blocking mode on Unix. The relay uses `SyscallConn.Control` when it
needs the number without changing those flags. With nonblocking handles, Go
parks the copy goroutines in its I/O poller when the kernel would block. Closing
the master and reopened TTY wakes those waits. A blocking Linux read can keep its own reference to
the open file and wait after another thread closes the FD.
[Linux `dup(2)`](https://man7.org/linux/man-pages/man2/dup.2.html) · [Linux `close(2)`](https://man7.org/linux/man-pages/man2/close.2.html#CAVEATS)

Each supervisor keeps its copy of the downstream slave open until the process
it supervises returns. When the last slave FD closes, the Linux PTY master
returns `EIO` after any buffered output. Both copy tasks treat `EIO` and
`os.ErrClosed` as endpoint closure and can finish independently. The supervising scope controls
shutdown. Cancellation closes the master and reopened TTY immediately, so
buffered output can be lost. Once the copy tasks stop, the relay restores
the TTY mode through the original descriptor.

Each relay forwards input when stdin is a terminal. It switches the upstream
terminal to raw input mode if needed and restores the original settings after
the copy tasks stop. The transport slave goes through raw-mode setup twice.
The launcher configures raw input and disables output processing when it opens
the slave. Later, with terminal stdin, container init runs its raw-input setup
on that same slave as the upstream terminal. The second pass skips writing the
settings if the slave is already in raw input mode.

The host terminal retains its original settings until the launcher starts the
relay. Keystrokes during startup can be echoed, buffered, edited, or interpreted
as signals under those settings. Entering raw mode cannot undo those effects,
and any unread bytes can reach the workload once forwarding starts.

When stdin is redirected and an output is a terminal,
the relay discards terminal input as it becomes readable and continues to
forward output. It preserves the host terminal’s input settings in this case
so Ctrl+C can still send `SIGINT` to Code Box when signal handling is enabled.
With terminal stdin, Ctrl+C is forwarded to the workload PTY as a byte.
Code Box performs no terminal input flush on exit. Bytes it
never read, including an unfinished line in canonical mode, can remain queued
for the shell.

## Validation

```sh
go test -race ./...
go vet ./...
```

Tests cover policy, project selection, environment filtering, harness configuration,
sandbox files, and live crun tests for privilege dropping, mounts, terminal
I/O, exit status, and cancellation.

Before starting the harness, container init checks filesystem and network isolation, dropped privileges,
nested namespace creation, and writable project and sandbox home directories.
It runs the harness version command and lists models from the
configured endpoint. If a model is configured, its ID must appear in the list.
The sandbox network policy must permit access to the endpoint.

A live integration test creates and removes a rootless container using local test
servers, checks filesystem/privilege isolation, and verifies explicit
IPv4/IPv6 TCP/UDP-port whitelist rules. It also verifies the preserved
working directory, read-only Git metadata and host settings, writable session
state, isolation of host files, and persistent isolated caches. It
uses a test executable inside the container. Each address-family test needs a
non-loopback address on the host.

```sh
POMPON_CRUN_INTEGRATION=1 go test -run '^TestCrunIntegration$' -v .
```
