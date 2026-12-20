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
(source in [`docs/`](docs/index.md)), with guides, complete
[examples](docs/examples/index.md) and a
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
credential that can manage runners ([Credentials](docs/guides/credentials.md)). The
repository must be private, or the organization runner group must not
allow public repositories ([why](docs/guides/configuration.md#public-repositories)).

1. **Install ghsr.** Download the archive for your OS and architecture from
   the [releases](https://github.com/toilops/github-self-hosted-runners/releases)
   (verify it: [RELEASING.md](docs/getting-started/install.md#verify-it)), or with Go:

   ```sh
   go install github.com/toilops/github-self-hosted-runners/cmd/ghsr@latest
   ```

2. **Write a config.**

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

   Ctrl-C cancels running jobs gracefully and removes the registrations.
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
| [Install](docs/getting-started/install.md) | Download, verify the signature, upgrade. |
| [Credentials](docs/guides/credentials.md) | GitHub App or token, and keeping the key encrypted (systemd credentials, macOS keychain). |
| [Configuration](docs/guides/configuration.md) | Pools, labels, limits, public-repository safety. [Every setting](examples/config.yaml). |
| [Runner image](docs/guides/image.md) | How the image stays current, and baking tools into it. |
| [Running in the background](docs/guides/service.md) | systemd and launchd services, logs, upgrades. |
| [Security model](docs/security.md) | What a job can and can't do. |
| [Troubleshooting](docs/guides/troubleshooting.md) | `ghsr doctor` and common problems. |
| [Examples](docs/examples/index.md) | One repository, an organization, runner sizes, workflows, Node in the image, a Linux server, a Mac. |

## Development

```sh
go test ./...                                   # unit tests
go test -tags e2e -v ./internal/supervisor/     # real Docker, no root needed
```

More in [Development](docs/project/development.md). Releases:
[RELEASING.md](RELEASING.md). Security issues: [SECURITY.md](SECURITY.md).
