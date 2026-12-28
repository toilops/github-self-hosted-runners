# ghsr: GitHub self-hosted runners in Docker, one job per container

`ghsr` is a single binary that turns any machine with Docker into a set of
hardened, ephemeral GitHub Actions runners. Every job gets a brand-new
container that is deleted when the job ends, registered just in time from
the host, running as an unprivileged user with no capabilities and no route to
your LAN, the host, cloud metadata or IPv6.

```sh
ghsr config init --repo you/app --app-id 123456 --installation-id 7890123 --key ~/.config/ghsr/app.pem
ghsr up
```

Works on Linux and macOS, with Docker Engine, Docker Desktop, OrbStack or
Colima (anything the `docker` CLI talks to). Repository and organization
runners.

**Documentation: <https://toilops.github.io/github-self-hosted-runners/>**
(source in [`docs/`](https://github.com/toilops/github-self-hosted-runners/tree/main/docs)), with guides, complete
[examples](https://toilops.github.io/github-self-hosted-runners/examples/) and a
[CLI reference](https://toilops.github.io/github-self-hosted-runners/reference/cli/)
generated from the binary.

## How it works

```
 your machine
 ┌──────────────────────────────────────────────────────────────────────┐
 │ ghsr up                                                              │
 │   holds the GitHub App key / PAT (never leaves the host)             │
 │   per runner slot, forever:                                          │
 │     1. start a network holder and load its firewall rules            │
 │     2. POST generate-jitconfig ─────────────────────► GitHub API      │
 │     3. docker run localhost/ghsr-runner (JIT config via env)         │
 │          in the holder's network · uid 1001 · cap-drop ALL           │
 │          no-new-privileges · no sudo · time and memory limits        │
 │          runs exactly one job, then the container is gone            │
 │     4. deregister if it stopped before finishing a job               │
 │   daily: newer actions/runner? rebuild image; next jobs use it       │
 └──────────────────────────────────────────────────────────────────────┘
```

The important property: **the long-lived credential never enters a
container.** `ghsr` asks GitHub for a just-in-time runner configuration
that is good for one job on one ephemeral runner, and hands the container
only that. With a GitHub App, the tokens ghsr mints are further limited to
the one repository (or the runner permission alone) each pool needs. A job that compromises its container gets a runner that is about
to disappear, not the key that can register more.

## Quick start

You need Docker, a user that can run `docker` (no root needed), and a
credential that can manage runners ([Credentials](https://toilops.github.io/github-self-hosted-runners/guides/credentials/)). The
repository must be private, or the organization runner group must not
allow public repositories ([why](https://toilops.github.io/github-self-hosted-runners/guides/configuration/#public-repositories)).

1. **Install ghsr.** Download the archive for your OS and architecture from
   the [releases](https://github.com/toilops/github-self-hosted-runners/releases)
   (verify it: [Install → Verify it](https://toilops.github.io/github-self-hosted-runners/getting-started/install/#verify-it)), or with Go:

   ```sh
   go install github.com/toilops/github-self-hosted-runners/cmd/ghsr@latest
   ```

2. **Write a config.** The quickest way is `ghsr init --repo you/app` (or
   `--org your-org`): it creates a private GitHub App for ghsr in your
   browser, stores its key encrypted where it can (systemd credentials as
   root on Linux, the keychain on macOS), installs it and writes the config.
   Or, with a credential you already have:

   ```sh
   # GitHub App (recommended)
   ghsr config init --repo you/app --labels app \
     --app-id 123456 --installation-id 7890123 --key ~/.config/ghsr/app.pem

   # or a fine-grained PAT, for an organization
   ghsr config init --org your-org --labels your-org --token-file ~/.config/ghsr/token
   ```

   This writes `~/.config/ghsr/config.yaml`. Check it reaches GitHub and
   Docker:

   ```sh
   ghsr config check
   ```

3. **Start it.**

   ```sh
   ghsr up
   ```

   The first start builds the runner image (a few minutes). Then the runners
   appear under *Settings → Actions → Runners* and pick up jobs with:

   ```yaml
   runs-on: [self-hosted, app]
   ```

   Ctrl-C lets running jobs finish, removes the registrations and exits.
   Press it again to cancel the jobs instead.
   Only one `ghsr up` runs per config file.

4. **Run it in the background** once it works, so it keeps going without
   a terminal and starts at boot:

   ```sh
   ghsr service install
   ghsr logs -f
   ```

## Documentation

| | |
|---|---|
| [Install](https://toilops.github.io/github-self-hosted-runners/getting-started/install/) | Download, verify the signature, upgrade. |
| [Credentials](https://toilops.github.io/github-self-hosted-runners/guides/credentials/) | GitHub App or token, and keeping the key encrypted (systemd credentials, macOS keychain). |
| [Configuration](https://toilops.github.io/github-self-hosted-runners/guides/configuration/) | Pools, labels, limits, public-repository safety. [Every setting](https://toilops.github.io/github-self-hosted-runners/reference/config/). |
| [Runner image](https://toilops.github.io/github-self-hosted-runners/guides/image/) | How the image stays current, and baking tools into it. |
| [Running in the background](https://toilops.github.io/github-self-hosted-runners/guides/service/) | systemd and launchd services, logs, upgrades. |
| [Security model](https://toilops.github.io/github-self-hosted-runners/security/) | What a job can and can't do. |
| [Troubleshooting](https://toilops.github.io/github-self-hosted-runners/guides/troubleshooting/) | `ghsr doctor` and common problems. |
| [Examples](https://toilops.github.io/github-self-hosted-runners/examples/) | One repository, an organization, runner sizes, workflows, Node in the image, a Linux server, a Mac. |

## Development

```sh
go test ./...                                   # unit tests
go test -tags e2e -v ./internal/supervisor/     # real Docker, no root needed
```

More in [Development](https://toilops.github.io/github-self-hosted-runners/project/development/). Releases:
[RELEASING.md](https://github.com/toilops/github-self-hosted-runners/blob/main/RELEASING.md). Security issues: [SECURITY.md](https://github.com/toilops/github-self-hosted-runners/blob/main/SECURITY.md).
