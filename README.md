# ghsr: GitHub self-hosted runners in Docker, one job per container

`ghsr` is a single binary that turns any machine with Docker into a set of
hardened, ephemeral GitHub Actions runners. Every job gets a brand-new
container that is deleted when the job ends, registered just in time from
the host, running as an unprivileged user with no capabilities and (on
Linux) no route to your LAN, the host or cloud metadata.

```sh
ghsr config init --repo you/app --token-file ~/.config/ghsr/token
ghsr up
```

Works on Linux and macOS, with Docker Engine, Docker Desktop, OrbStack or
Colima (anything the `docker` CLI talks to). Repository and organization
runners.

- [How it works](#how-it-works)
- [Quick start](#quick-start)
- [Credentials](#credentials)
- [Configuration](#configuration)
- [Keeping the image current](#keeping-the-image-current)
- [Adding tools to the image](#adding-tools-to-the-image)
- [Security model](#security-model)
- [Running at boot](#running-at-boot)
- [Commands](#commands)
- [Development](#development)

## How it works

```
 your machine
 ┌──────────────────────────────────────────────────────────────────────┐
 │ ghsr up                                                              │
 │   holds the GitHub App key / PAT (never leaves the host)             │
 │   per runner slot, forever:                                          │
 │     1. firewall rules for the runner network (Linux)                 │
 │     2. POST generate-jitconfig ─────────────────────► GitHub API      │
 │     3. docker run --rm ghsr/runner:current  (JIT config via env)     │
 │          uid 1001 · cap-drop ALL · no-new-privileges · no sudo       │
 │          runs exactly one job, then the container is gone            │
 │     4. deregister if it stopped before finishing a job               │
 │   daily: newer actions/runner? rebuild image; next jobs use it       │
 └──────────────────────────────────────────────────────────────────────┘
```

The important property: **the long-lived credential never enters a
container.** `ghsr` asks GitHub for a just-in-time runner configuration
that is good for one job on one ephemeral runner, and hands the container
only that. A job that compromises its container gets a runner that is about
to disappear, not the key that can register more.

## Quick start

You need Docker and a credential that can manage runners
([Credentials](#credentials)).

1. **Install ghsr.** Download the archive for your OS and architecture from
   the [releases](https://github.com/toilops/github-self-hosted-runners/releases)
   (verify it: [RELEASING.md](RELEASING.md#verifying-a-release)), or with Go:

   ```sh
   go install github.com/toilops/github-self-hosted-runners/cmd/ghsr@latest
   ```

2. **Write a config.**

   ```sh
   # GitHub App (recommended)
   ghsr config init --repo you/app --labels fast \
     --app-id 123456 --installation-id 7890123 --key ~/.config/ghsr/app.pem

   # or a fine-grained PAT, for an organization
   ghsr config init --org your-org --token-file ~/.config/ghsr/token
   ```

   This writes `~/.config/ghsr/config.yaml`. Check it reaches GitHub:

   ```sh
   ghsr config check
   ```

3. **Start it.**

   ```sh
   ghsr up          # Linux: sudo ghsr up, for the egress firewall
   ```

   The first start builds the runner image (a few minutes). Then the runners
   appear under *Settings → Actions → Runners* and pick up jobs with:

   ```yaml
   runs-on: [self-hosted, linux, fast]
   ```

   Ctrl-C cancels running jobs gracefully and removes the registrations.

## Credentials

ghsr needs permission to register runners where they serve:

| Runners for | Permission |
|---|---|
| a repository | Repository → **Administration: Read and write** |
| an organization | Organization → **Self-hosted runners: Read and write** |

**GitHub App (recommended).** Tokens last an hour and are scoped to where
the App is installed.

1. *Settings → Developer settings → GitHub Apps → New GitHub App*
   (organization settings for an org-owned App). Untick *Webhook → Active*.
   Grant only the permission above. Create it and note the **App ID**.
2. *Generate a private key* (downloads a `.pem`). Store it with
   `chmod 600`; ghsr refuses keys other users can read.
3. *Install App* on the account, choosing only the repositories it serves.
   The installation URL ends in the **Installation ID**.

One App can serve several accounts: give a runner its own
`installation_id` when it lives on a different account from the default.

**Fine-grained personal access token.** Quicker to set up; it lives as long
as you let it. Create one at
<https://github.com/settings/personal-access-tokens/new?name=ghsr&administration=write>,
choose the resource owner and repositories, check the permission from the
table, and set an expiry. Save it to a file with `chmod 600`, or point
`auth.token.env` at an environment variable.

## Configuration

`~/.config/ghsr/config.yaml` by default (`$XDG_CONFIG_HOME` is honoured);
`-c` or `$GHSR_CONFIG` to use another. Relative paths inside resolve against
the file's directory. Every setting, with defaults, is in
[examples/config.yaml](examples/config.yaml). In short:

```yaml
auth:
  github_app: {app_id: 123456, installation_id: 7890123, private_key_file: app.pem}

image:
  auto_update: daily       # off | daily | weekly
  extra: node.Dockerfile   # optional, see "Adding tools to the image"

network:
  firewall: true           # Linux only
  allow_dns: []            # LAN resolvers, if the host uses one

runners:
  - name: app
    repository: you/app
    labels: [fast]
    count: 2               # runners waiting for jobs at once
  - name: org
    organization: your-org
    runner_group: Default
```

Unknown keys are errors, so a typo doesn't quietly fall back to a default.
ghsr refuses to serve a **public** repository unless the runner sets
`allow_public: true`: anyone who can open a pull request could run code on
your machine.

## Keeping the image current

The runner image is built **locally** from a Dockerfile embedded in ghsr, on
top of GitHub's official `ghcr.io/actions/actions-runner` (the image Actions
Runner Controller uses), pinned by digest.

- `ghsr up` checks for a newer runner release at start and then daily (or
  weekly, per `image.auto_update`). When there is one it rebuilds and the
  **next job of every runner starts from the new image**. Running jobs
  finish on the old one; nothing restarts.
- `ghsr image update` does the same check on demand; `ghsr image prune`
  removes old versions.
- `image.runner_version: 2.339.1` pins a version and turns updates off.

Staying current matters: GitHub stops sending jobs to self-hosted runners
that fall too far behind, and an outdated image makes the runner download
and self-update at the start of every job.

Versions come from the image registry, not the releases page, so ghsr only
moves to a version once its image is published. A new ghsr release also
ships a newer default.

## Adding tools to the image

Jobs install toolchains with `setup-*` actions as usual. To bake something
in instead (faster, no download per job), point `image.extra` at a
Dockerfile that builds on ghsr's image:

```dockerfile
ARG GHSR_BASE
FROM ${GHSR_BASE}
USER root
RUN apt-get update && apt-get install -y --no-install-recommends postgresql-client \
 && rm -rf /var/lib/apt/lists/*
USER runner
```

ghsr rebuilds when the file changes. [examples/node.Dockerfile](examples/node.Dockerfile)
bakes Node 22 and yarn into the tool cache so `actions/setup-node` finds
them without downloading. Keep baked tools root-owned so a job can't swap
a binary the next job runs, and don't bake in project dependencies.

## Security model

What a job **can't** do:

- **See the credential.** The App key or PAT stays on the host; containers
  get a one-job JIT config, removed from the environment before job steps
  run.
- **Become root.** Jobs run as uid 1001; `sudo` is removed from the image;
  `no-new-privileges`; every capability dropped (`CapEff: 0`).
- **Leave anything behind.** Each job is a new container from the image,
  with no volumes; the next job starts clean. The tool cache is in the
  image, not a shared volume.
- **Reach the LAN, the host or cloud metadata** (Linux). Before every job
  ghsr makes sure `DOCKER-USER` rules drop traffic from the runner network
  to `10/8`, `172.16/12`, `192.168/16`, `100.64/10` (CGNAT, Tailscale),
  `169.254/16` (including `169.254.169.254`), and new connections to the
  host itself. Internet access is allowed.
- **Talk to other runners.** Each pool has its own network with
  inter-container traffic disabled.
- **Use Docker.** No socket is mounted. (Docker-in-Docker for trusted jobs
  is on the roadmap.)

What a job **can** do: use CPU, memory and PIDs up to the per-runner limits,
reach the internet, and read its own JIT runner config (every runner works
this way; it is good for this one ephemeral runner only).

**The firewall needs a Linux host running Docker natively, as root.** With
Docker Desktop, OrbStack or Colima (macOS, or Linux with Desktop) the
containers run inside a VM that host firewall rules can't reach, so ghsr
warns that jobs can reach your LAN. That is fine for your own repositories
on a laptop; for anything running other people's code, use a dedicated
Linux VM. Rootless Docker is in the same position. On AWS, also set the
instance's IMDSv2 hop limit to 1.

You are responsible for the host: a dedicated machine or VM, OS updates, and
rotating a PAT if you use one.

## Running at boot

`ghsr service install` is next on the roadmap. Until then:

**Linux (systemd)**, as root with the config at `/etc/ghsr/config.yaml`:

```ini
# /etc/systemd/system/ghsr.service
[Unit]
Description=ghsr GitHub Actions runners
Requires=docker.service
After=docker.service network-online.target
Wants=network-online.target

[Service]
ExecStart=/usr/local/bin/ghsr up -c /etc/ghsr/config.yaml
Restart=always
RestartSec=10
# Long enough for running jobs to be cancelled and deregistered.
TimeoutStopSec=120
KillMode=mixed

[Install]
WantedBy=multi-user.target
```

```sh
sudo systemctl daemon-reload && sudo systemctl enable --now ghsr
journalctl -u ghsr -f
```

**macOS (launchd):** a LaunchAgent that runs `ghsr up` with
`KeepAlive` set, so it starts at login once Docker Desktop is up.

## Commands

| Command | What it does |
|---|---|
| `ghsr config init` | Write a starter config (`--repo` or `--org`, plus a credential). |
| `ghsr config check` | Validate the config and test the credential against every runner's scope. |
| `ghsr up` | Build the image if needed, keep every pool's runners waiting for jobs, update the image on schedule. |
| `ghsr status` | Image version and the job containers running now. |
| `ghsr down` | Stop job containers, remove their registrations, networks and firewall rules (after a crash; Ctrl-C on `up` already cleans up). |
| `ghsr image build` | Build now (`--runner-version` for a specific one). |
| `ghsr image update` | Rebuild if a newer runner is out. |
| `ghsr image prune` | Remove old images. |
| `ghsr version` | Print versions. |

## Development

```sh
go test ./...                                      # unit tests
go test -c -tags e2e -o /tmp/ghsr.e2e ./internal/supervisor/ \
  && (cd internal/supervisor && sudo /tmp/ghsr.e2e -test.v)   # real Docker + iptables
```

The end-to-end test builds the embedded Dockerfile on a stand-in base image
whose `run.sh` reports what a job can see (uid, capabilities, sudo, files
from the previous job, whether the LAN and metadata are reachable), runs
jobs through the supervisor against a fake GitHub, and checks a graceful
stop deregisters the runner. CI runs it on every pull request, plus a build
of the real image.

Roadmap: `ghsr service install` (systemd and launchd), a guided `ghsr init`
that creates the GitHub App through the App manifest flow, keychain storage
for credentials, `ghsr doctor`, `ghsr logs`, Docker-in-Docker for trusted
jobs, Sysbox.

Releases: [RELEASING.md](RELEASING.md).
