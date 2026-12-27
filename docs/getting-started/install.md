# Install

ghsr is one static binary for Linux and macOS, on amd64 and arm64. It needs
the `docker` CLI and a Docker engine it can reach (Docker Engine, rootless
Docker, Docker Desktop, OrbStack or Colima).

## Install script

```sh
curl --proto '=https' --tlsv1.2 -fsSL https://github.com/toilops/github-self-hosted-runners/releases/latest/download/install.sh | sh
```

It picks the archive for your platform, checks it against the release's
checksums, and puts `ghsr` in `/usr/local/bin`, with `sudo` if that needs
it. If [cosign](https://docs.sigstore.dev/) is installed (version 3, or a
recent 2) it also checks the signature on the checksums, which proves who
published them; without cosign it says so and goes by the checksums alone. If a check fails, it installs
nothing.

To choose the version or the directory, or to fail when the signature can't
be checked:

```sh
curl --proto '=https' --tlsv1.2 -fsSL https://github.com/toilops/github-self-hosted-runners/releases/latest/download/install.sh |
  GHSR_VERSION=0.2.0 GHSR_INSTALL_DIR=~/.local/bin GHSR_REQUIRE_SIGNATURE=1 sh
```

## Homebrew

On macOS and Linux:

```sh
brew install toilops/tap/ghsr
```

Homebrew checks the download against the checksum in the tap. It doesn't
check the cosign signature.

!!! note "System services on Linux"

    A system service (`sudo ghsr service install`) needs a ghsr that only
    root can change, or whoever can change it becomes root. Homebrew's
    belongs to your user, as does one in `~/.local/bin`, so ghsr refuses
    them there: use the install script with its default directory. Your own
    user service can use any of them.

## By hand

Download the archive for your platform from the
[releases page](https://github.com/toilops/github-self-hosted-runners/releases),
with the checksums file and its signature bundle:

| File | What it is |
|---|---|
| `ghsr_<version>_<os>_<arch>.tar.gz` | the binary, `LICENSE`, `README.md` and `examples/` |
| `ghsr_<version>_SHA256SUMS` | SHA-256 of every archive |
| `ghsr_<version>_SHA256SUMS.sigstore.json` | cosign signature over the checksums |

```sh
V=$(gh release view --repo toilops/github-self-hosted-runners --json tagName --jq '.tagName[1:]')   # the latest, or e.g. V=0.1.1
OS=linux         # or darwin
ARCH=amd64       # or arm64
gh release download "v${V}" --repo toilops/github-self-hosted-runners \
  --pattern "ghsr_${V}_${OS}_${ARCH}.tar.gz" --pattern "ghsr_${V}_SHA256SUMS*"
```

### Verify it

The checksums file is signed keyless with [cosign](https://docs.sigstore.dev/):
the signature proves it was produced by this repository's release workflow
for that tag. Check the signature, then the archive against the checksums:

```sh
cosign verify-blob \
  --bundle "ghsr_${V}_SHA256SUMS.sigstore.json" \
  --certificate-identity "https://github.com/toilops/github-self-hosted-runners/.github/workflows/release.yml@refs/tags/v${V}" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  "ghsr_${V}_SHA256SUMS"

sha256sum --ignore-missing -c "ghsr_${V}_SHA256SUMS"     # macOS: shasum -a 256 --ignore-missing -c
```

`Verified OK` and `ghsr_<version>_<os>_<arch>.tar.gz: OK` mean the archive
is exactly what the release workflow built from that tag.

### Put it on your PATH

```sh
tar -xzf "ghsr_${V}_${OS}_${ARCH}.tar.gz" ghsr
sudo install -m 0755 ghsr /usr/local/bin/ghsr
ghsr version
```

## With Go

```sh
go install github.com/toilops/github-self-hosted-runners/cmd/ghsr@latest
```

This builds from source; `ghsr version` then reports the module version.

## Upgrading

`ghsr doctor` says when a newer release is out. Install it the same way as
the first time (`brew upgrade ghsr` with Homebrew).

If ghsr runs as a service, the old version keeps running until the service
restarts, so run `ghsr service install` again afterwards. It restarts the
service if the running process is an older ghsr or the unit changed, and
refuses while jobs are running unless you pass `--force`. Until then,
`ghsr service status` and `ghsr doctor` say the running version is behind
([Running in the background](../guides/service.md)).

## Shell completion

```sh
source <(ghsr completion bash)      # add to ~/.bashrc; also zsh, fish
```

Next: [Quick start](quick-start.md).
