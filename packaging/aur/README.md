# AUR packaging

`PKGBUILD` builds `code-box-git` from the default branch of
`https://github.com/pompon0/pompon0-qwen`. Change `url` if the public repository
uses a different name. This VCS package needs no release tags: `pkgver()` uses
the upstream commit count and abbreviated commit ID.

The package installs `/usr/bin/code-box` and its documentation. Pacman
manages the launcher and its sandbox dependencies, including crun, pasta, the containers-common seccomp profile, Node.js 22 or
later, and npm. Before starting the sandbox, the launcher prepares the release or
dist-tag selected by `--harness-version` (default `latest`). The launcher uses the
host npm configuration and disables lifecycle scripts during setup. It mounts
the selected harness installation read-only while npm inside the sandbox uses its
own persistent cache.
By default each named sandbox uses `~/.cache/code-box/<sandbox name>` as its
writable home. The launcher installs the selected harness on first use. The
package does not run npm or modify user configuration during pacman installation.

Runtime mounting structure:

- Configured sandbox home → sandbox `HOME`: writable state and caches shared
  across runs of that sandbox.
- The launcher supplies the model and endpoint to the selected harness on each run. Sign-in
  state persists in the sandbox home.
- Selected repository → the same absolute path: writable, except its root
  `.git` is mounted read-only.
- Host `/usr` → sandbox `/usr`: read-only programs and libraries.
- Host `/dev/net/tun` → sandbox `/dev/net/tun` as a writable device bind mount.
- Launcher executable → sandbox `/opt/code-box`: read-only launcher and health-check.
- Selected host npm cache entry → sandbox `/opt/code-box-harness`: read-only package and dependencies.
- `/tmp/code-box-crun-*/rootfs/` → sandbox `/`: a temporary skeleton
  created in the generated OCI bundle.
- Fresh tmpfs mounts → sandbox `/tmp` and `/run`: writable temporary files.
- Manual harness sessions and ordinary host caches are not mounted. Shared state
  and caches persist; temporary mounts and skeletons are removed after the run.

See the main README for the complete mount layout and cleanup behavior.

The launcher runs crun directly with cgroups disabled. The crun and pasta
runners use separate private directories for their runtime files.

Configure named sandboxes in `~/.config/code-box/settings.yaml`. Each entry
selects `qwen-code` (the default), `claude-code`, or `codex` using `harness`.
Set `url` to the API base URL and `protocol` to `openai-chat-completions`,
`openai-responses`, or `anthropic-messages`. Qwen supports all three, Claude
supports `anthropic-messages`, and Codex supports `openai-responses`. The `network` list accepts
`public`, `private`, `all`, and TCP/UDP `host:port`
entries. An empty list leaves the sandbox with only its own localhost.
Connected runs install the firewall and start pasta before crun. The launcher
resolves endpoint names on the host and writes them to the sandbox's
`/etc/hosts`. The sandbox network list controls access.

## Before submitting

* Make the GitHub repository public and commit the application source.
* Select an upstream license and add its `LICENSE` file. Replace `unknown` in
  `PKGBUILD` with the matching SPDX identifier. The packaging recipe currently
  records the absence of an upstream license rather than assuming permission.
* Add the maintainer contact address to the `PKGBUILD` header.
* Check that `code-box-git` remains available in the AUR and that the
  application is not already in Arch's official repositories.
* Create an AUR account and register an SSH public key.

GitHub hosts the application; the AUR hosts a separate Git repository containing
the packaging files. Uploading to GitHub alone does not register an AUR package.

## Validate and publish

From the application repository, create a separate AUR checkout:

```sh
git -c init.defaultBranch=master clone \
  ssh://aur@aur.archlinux.org/code-box-git.git ../code-box-aur
cp packaging/aur/PKGBUILD ../code-box-aur/
cd ../code-box-aur
makepkg --nobuild --nodeps
makepkg --printsrcinfo > .SRCINFO
```

The source-only step fetches the public GitHub repository and replaces the
recipe's bootstrap `r0.g0000000` version with its actual commit-derived version.
It does not install anything. Dependency checks are deferred to the clean chroot.

Build and test the package in a clean Arch chroot using `devtools`:

```sh
extra-x86_64-build
```

The build requires Arch's `go>=2:1.27.3`, including its package epoch. Automatic
toolchain downloads are disabled so the declared build dependency is enforced.
Go caches are kept under `$srcdir`. The package runs tests and `go vet`. Live
crun tests require a build environment that permits unprivileged user namespaces.
The `prepare()` phase downloads the versions pinned by `go.mod` and `go.sum`
before building.

Inspect the resulting package with `namcap` and confirm its contents with
`bsdtar -tf` before submitting. Regenerate metadata after any recipe changes:

```sh
makepkg --printsrcinfo > .SRCINFO
git add PKGBUILD .SRCINFO
git commit -m "Package code-box-git"
git push origin master
```

Only publish packaging files to this AUR checkout, not the Go source tree or
built package archives. Choose a license for the packaging files too; Arch
recommends 0BSD for packaging contributions. Include that license in the AUR
repository separately from the application's license.

After publication, AUR users can install `code-box-git` with their preferred
AUR tooling. It will not become available through `pacman -S` alone: that command
uses configured binary repositories, while the AUR distributes build recipes.

## Updates

The VCS source follows the upstream default branch. Users' VCS update tooling
detects upstream commits; don't push AUR commits solely to bump `pkgver`.
When dependencies, build steps, or other packaging details change, update the
recipe, bump `pkgrel` as appropriate, regenerate `.SRCINFO`, and push the changes.
Keep the copy in this repository synchronized with the AUR checkout.

For a future tagged release, add a separate `code-box` package using a
specific release archive and its SHA-256 checksum. The `-git` package already
provides and conflicts with that package name.

References:

* [AUR submission guidelines](https://wiki.archlinux.org/title/AUR_submission_guidelines)
* [Go package guidelines](https://wiki.archlinux.org/title/Go_package_guidelines)
* [PKGBUILD manual](https://man.archlinux.org/man/PKGBUILD.5.en)
* [.SRCINFO format](https://wiki.archlinux.org/title/.SRCINFO)
