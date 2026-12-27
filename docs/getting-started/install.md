# Install

ghsr is one static binary for Linux and macOS, on amd64 and arm64. It needs
the `docker` CLI and a Docker engine it can reach (Docker Engine, rootless
Docker, Docker Desktop, OrbStack or Colima).

## From a release

Download the archive for your platform from the
[releases page](https://github.com/toilops/github-self-hosted-runners/releases),
with the checksums file and its signature bundle:

| File | What it is |
|---|---|
| `ghsr_<version>_<os>_<arch>.tar.gz` | the binary, `LICENSE`, `README.md` and `examples/` |
| `ghsr_<version>_SHA256SUMS` | SHA-256 of every archive |
| `ghsr_<version>_SHA256SUMS.sigstore.json` | cosign signature over the checksums |

```sh
V=0.1.0          # the release you want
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

Replace the binary the same way. If ghsr runs as a service, run
`ghsr service install` again afterwards: it rewrites the unit for the new
binary and restarts the service only if the unit changed, and refuses
while jobs are running unless you pass `--drain` (let them finish first) or
`--force` (cancel them)
([Running in the background](../guides/service.md)).

## Shell completion

```sh
source <(ghsr completion bash)      # add to ~/.bashrc; also zsh, fish
```

Next: [Quick start](quick-start.md).
