<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="https://raw.githubusercontent.com/getdovy/dovy/main/.github/logo/dovy-wordmark-dark.svg">
    <img alt="dovy" src="https://raw.githubusercontent.com/getdovy/dovy/main/.github/logo/dovy-wordmark.svg" height="64">
  </picture>
</p>

<p align="center">
  Newer and missing software for Debian stable, on top of apt.<br>
  Not part of Debian.
</p>

<p align="center">
  <a href="https://github.com/getdovy/dovy/releases/latest"><img alt="Latest release" src="https://img.shields.io/github/v/release/getdovy/dovy"></a>
  <a href="LICENSE"><img alt="Licence" src="https://img.shields.io/github/license/getdovy/dovy"></a>
</p>

## Overview

dovy installs software Debian stable does not ship, newer versions of
software it does, and system setup such as backports, firmware and drivers.

Each piece of software is a recipe in a signed catalog,
[dovy-catalog](https://github.com/getdovy/dovy-catalog). dovy builds a
Debian package from it locally and installs the package with apt. Every
change is shown as a plan and confirmed first. dpkg and apt remain the
record of what is installed.

## Requirements

- Debian 13 (trixie), amd64.
- A user with `sudo`.

## Install

From the [latest release](https://github.com/getdovy/dovy/releases/latest),
download the `.deb` and `SHA256SUMS`, then:

```sh
sha256sum -c SHA256SUMS
sudo apt install ./dovy_*.deb
```

`dovy upgrade` then updates dovy too.

## Use

```sh
dovy update                 # fetch and verify the catalog
dovy list                   # installed recipes; --all: the whole catalog
dovy search browser         # by name and description
dovy show firefox           # details of one recipe
dovy install firefox        # plan, confirm, install
dovy upgrade                # one plan for everything
dovy remove firefox         # plan, confirm, remove
```

| Command | Does |
|---|---|
| `install <recipe>...` | plan, confirm, install, dependencies included |
| `install --reinstall [--restore-config] <recipe>...` | install again; `--restore-config` also restores config files, edited ones kept as `*.dpkg-old` |
| `remove <recipe>...` | plan, confirm, remove; replaced Debian packages come back |
| `update` | fetch the newest trusted catalog release; changes nothing |
| `upgrade` | one plan for installed recipes and Debian's upgrade; an outdated dovy first |
| `list [--all \| --updates \| --orphaned]` | installed recipes, the whole catalog, those with an update, those dropped from the catalog |
| `search <word>` | recipes by name and description |
| `show <recipe> [--recipe \| --diff]` | details, the recipe file, or changes since install |
| `check` | report problems; changes nothing |
| `clean` | delete dovy's cache and, once confirmed, apt's |

More: `man dovy`.

## How it works

- The catalog is a git repository; each release is a tag signed by the
  project's key. dovy uses the newest release it trusts, refuses unsigned
  or edited ones, and never goes back to an older one.
- Downloads are checked against the sha256 in the recipe. Vendor
  repositories are checked by key fingerprint and pinned to the packages
  recipes name.
- Plans use refreshed package lists. No package is downloaded before the
  plan is confirmed. The order: plan, confirmation, password, downloads,
  builds, one apt transaction.
- Packages are built locally into a repository at `/var/lib/dovy/repo`,
  source builds in an unprivileged sandbox.
- Downloads are deleted once installed. To keep them, set
  `APT::Keep-Downloaded-Packages "true";` in `/etc/apt/apt.conf.d/`.
- dovy runs as a regular user and uses `sudo` only when root is needed.
- A recipe's shell setup (fzf's keys, starship's prompt) is a file of its
  package. Bash and zsh load it through one line in `~/.bashrc` or
  `~/.zshrc`, shown when missing; fish needs none.

## Removing dovy

Remove the recipes first, then dovy:

```sh
dovy list
dovy remove <recipe>...
sudo apt purge dovy
```

`purge` also removes dovy's records and logs. Left in the home folder: the
catalog in `~/.local/share/dovy`, and the cache in `~/.cache/dovy`, which
`dovy clean` deletes.

## Limits

- Debian 13, amd64 only.
- Secure Boot: the steps a recipe needs, such as enrolling DKMS's key, are
  shown, not run.
- No `--yes`: every change is confirmed.

## Building

Needs Go (Debian 13's `golang-go`); `make deb` needs Docker.

```sh
make            # ./dovy
make test       # format, vet, tests
make deb        # dist/dovy_<version>_amd64.deb and SHA256SUMS
```

## Reporting problems

Problems with dovy: [issues](https://github.com/getdovy/dovy/issues).
Recipes, requests and broken recipes:
[dovy-catalog](https://github.com/getdovy/dovy-catalog/issues/new/choose).
Security problems, privately:
[SECURITY.md](https://github.com/getdovy/.github/blob/main/SECURITY.md).

## Licence

GPL-3.0-or-later: [LICENSE](LICENSE). Name and logo:
[TRADEMARKS.md](TRADEMARKS.md).
