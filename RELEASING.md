# Releasing

Releases are cut by pushing a version tag. `.github/workflows/release.yml`
then:

1. runs `go mod verify`, `go mod tidy -diff`, `go vet` and `go test`;
2. waits for a reviewer to approve the `release` environment;
3. runs [GoReleaser](https://goreleaser.com) (`.goreleaser.yaml`), which
   - builds `ghsr` for linux and darwin (amd64 and arm64) and packs
     each into `ghsr_<version>_<os>_<arch>.tar.gz`;
   - writes `ghsr_<version>_SHA256SUMS`;
   - signs that file with [cosign](https://docs.sigstore.dev/) keyless
     signing: Sigstore issues a short-lived certificate for this workflow's
     GitHub OIDC identity, and the signature is recorded in the public Rekor
     transparency log. The bundle is
     `ghsr_<version>_SHA256SUMS.sigstore.json`;
   - publishes the GitHub release with the archives, `install.sh`,
     checksums, bundle and a changelog;
4. adds a SLSA build provenance attestation for the archives and checksums
   (public repositories only; GitHub needs Enterprise Cloud for attestations
   on private ones, so the step is skipped while the repository is private);
5. for full releases, updates the Homebrew cask
   ([Homebrew tap](#homebrew-tap)) and the
   [documentation site](#documentation-site).

No signing keys are stored anywhere: the signature proves the file came from
`release.yml` running on a tag of this repository.

## Cutting a release

1. Tag a commit on `main` and push the tag:

   ```sh
   git switch main && git pull
   git tag -s v0.2.0 -m "v0.2.0"    # -a if you don't sign tags
   git push origin v0.2.0
   ```

2. Approve the run: the release job waits on the `release` environment.
   Check that the tag and commit are the ones you meant, then *Review
   deployments → Approve*. Nothing is built, signed or published before that.
3. Watch the release workflow. Tags with a pre-release suffix
   (`v0.2.0-rc.1`) become GitHub pre-releases.

To redo a release whose run failed before anything was published, delete the
tag (locally and on GitHub) and push it again, or tag the next patch version.

### Repository settings

Set these up **before the next tag**. If the `release` environment doesn't
exist when a release runs, GitHub creates it with no protection rules and
the job runs without waiting for anyone.

The `release` environment (Settings → Environments → `release`):

- **Required reviewers:** the maintainers who may approve releases, with
  *Prevent self-review* off if you are the only one.
- **Deployment branches and tags:** *Selected branches and tags*, with one
  tag rule `v*` and no branch rules, so only release tags can enter it.
- **Allow administrators to bypass:** off.

Required alongside it:

- **A tag ruleset for `v*`** that only maintainers can create, and that
  blocks updates and deletions, so a release tag can't be moved after the
  fact. This is the control the signature really rests on: the
  `environment:` line lives in the `release.yml` of the tagged commit, so
  anyone who can push a `v*` tag could tag a commit without it, and the
  signature would still verify as `release.yml@refs/tags/<tag>`.
- **Immutable releases** (Settings → General → Releases), so published
  assets can't be replaced. `install.sh` is one of them, and it is what
  checks the others for people who don't check by hand.

### Homebrew tap

`brew install toilops/tap/ghsr` installs the cask in
[toilops/homebrew-tap](https://github.com/toilops/homebrew-tap). GoReleaser
writes it, and the `homebrew` job commits it there after a full release.

Whoever can write to the tap decides what `brew upgrade` installs: Homebrew
checks a download against the SHA-256 in the cask, not against the cosign
signature. So keep the tap as closed as this repository. One-time setup,
**before the next release**, since the install docs describe it:

1. Create the public repository `toilops/homebrew-tap`, with a README so it
   has a default branch. Give nobody else write access.
2. Add a branch ruleset for its default branch that blocks force pushes and
   deletions, so a bad change can't be hidden.
3. Create a fine-grained token with `toilops` as the resource owner, access
   to only that repository, *Contents: Read and write*, and an expiry of 90
   days or less.
4. In this repository, create the environment `homebrew-tap` with one
   deployment **tag** rule, `v*`, and save the token there as the secret
   `HOMEBREW_TAP_TOKEN`.

Without the secret the job does nothing. If the token has expired, only
that job fails: the release, its provenance and the docs are already
complete. Save a new token, then use *Re-run failed jobs* on that run.

## Documentation site

`.github/workflows/docs.yml` builds the site in `docs/` with
[Zensical](https://zensical.org) on every pull request and push to `main`,
failing on broken links. It is published to GitHub Pages at
<https://toilops.github.io/github-self-hosted-runners/> in two ways:

- **With each release.** `release.yml` calls `docs.yml` as its last job,
  after the release was approved and published, so the site never
  describes a version you can't download. Pre-release tags leave the site
  as it is. The CLI reference is generated from the tagged code.
- **By hand**, for a docs fix between releases: *Actions → docs → Run
  workflow* on `main` (or on a release tag, to republish it). A run on
  `main` publishes **everything merged since the last release**, including
  docs for commands and flags no release has yet; the CLI reference then
  says "unreleased" with the commit. Runs on other branches build but don't
  publish.

One-time setup:

1. *Settings → Pages → Build and deployment → Source:* **GitHub Actions**.
2. *Settings → Environments → `github-pages` → Deployment branches and
   tags:* keep `main` and add a **tag** rule `v*`. Without it, the deploy
   from a release is refused by the environment's protection rules.

**Before the next release, the site must be live.** ghsr itself links to
it: the starter config from `ghsr config init` and the `Documentation=`
line of the service units it installs. GitHub Pages needs the repository
to be **public** on a free organization plan (private repositories need
GitHub Team or Enterprise, and the site is still public unless the
organization is on Enterprise Cloud). So make the repository public and do
the setup above first, or those links are dead in what you ship.

The service unit's link changed from a README anchor to the site, so after
upgrading, the next `ghsr service install` sees a changed unit and restarts
the service (refusing while jobs run, unless `--force`). Mention it in the
release notes.

## Updating the tools

The release job holds a write token and the OIDC token that signs, so it
runs no third-party actions. GoReleaser and cosign are downloaded from their
GitHub releases and checked against SHA-256 values pinned in
`.github/workflows/release.yml` and `ci.yml`. Dependabot
doesn't update these. To bump one:

1. Take the new version's checksum from its release's checksums file
   (`checksums.txt` for GoReleaser, `cosign_checksums.txt` for cosign), and
   check it against the release asset's SHA-256 digest on GitHub.
2. Change the version and `*_SHA256` values in the workflows in one pull
   request. CI's `release config` job exercises the GoReleaser pin.

## Verifying a release

Download the archive for your platform, the checksums file and its signature
bundle from the release page, then:

```sh
V=$(gh release view --repo toilops/github-self-hosted-runners --json tagName --jq '.tagName[1:]')   # the latest, or e.g. V=0.1.1
cosign verify-blob \
  --bundle "ghsr_${V}_SHA256SUMS.sigstore.json" \
  --certificate-identity "https://github.com/toilops/github-self-hosted-runners/.github/workflows/release.yml@refs/tags/v${V}" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  "ghsr_${V}_SHA256SUMS"

sha256sum --ignore-missing -c "ghsr_${V}_SHA256SUMS"
```

`Verified OK` and `ghsr_<version>_<os>_<arch>.tar.gz: OK` mean the archive
is exactly what the release workflow built from that tag. On macOS use
`shasum -a 256 --ignore-missing -c`. Once the repository is public,
`gh attestation verify ghsr_${V}_linux_amd64.tar.gz --repo toilops/github-self-hosted-runners`
also checks its provenance.

While the repository is private, download the assets with an authenticated
client, for example `gh release download v${V} --repo toilops/github-self-hosted-runners`.
