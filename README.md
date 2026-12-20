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

- [How it works](#how-it-works)
- [Quick start](#quick-start)
- [Credentials](#credentials)
- [Keeping the key encrypted](#keeping-the-key-encrypted)
- [Configuration](#configuration)
- [Keeping the image current](#keeping-the-image-current)
- [Adding tools to the image](#adding-tools-to-the-image)
- [Security model](#security-model)
- [Running in the background](#running-in-the-background)
- [Troubleshooting](#troubleshooting)
- [Commands](#commands)
- [Development](#development)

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
credential that can manage runners ([Credentials](#credentials)). The
repository must be private, or the organization runner group must not
allow public repositories ([why](#public-repositories)).

1. **Install ghsr.** Download the archive for your OS and architecture from
   the [releases](https://github.com/toilops/github-self-hosted-runners/releases)
   (verify it: [RELEASING.md](RELEASING.md#verifying-a-release)), or with Go:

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

   Ctrl-C cancels running jobs gracefully and removes the registrations.
   Only one `ghsr up` runs per config file.

4. **Run it in the background** once it works, so it keeps going without
   a terminal and starts at boot:

   ```sh
   ghsr service install
   ghsr logs -f
   ```

## Credentials

ghsr needs permission to register runners where they serve:

| Runners for | Permission |
|---|---|
| a repository | Repository → **Administration: Read and write** |
| an organization | Organization → **Self-hosted runners: Read and write** |

Repository *Administration* is a powerful permission (it can change
settings and delete the repository); it is the only one GitHub offers for
repository runners. That is why ghsr keeps the credential on the host, and
why a GitHub App is the better choice: ghsr asks GitHub for installation
tokens limited to one repository and to the runner permissions, each valid
for an hour.

**GitHub App (recommended).**

1. *Settings → Developer settings → GitHub Apps → New GitHub App*
   (organization settings for an org-owned App). Untick *Webhook → Active*.
   Grant only the permission above. Create it and note the **App ID**.
2. *Generate a private key* (downloads a `.pem`). Store it with
   `chmod 600`; ghsr refuses keys other users can read.
3. *Install App* on the account, choosing only the repositories it serves.
   The installation URL ends in the **Installation ID**.

One App can serve several accounts: give a runner its own
`installation_id` when it lives on a different account from the default.

**Fine-grained personal access token.** Quicker to set up, but it lives as
long as you let it and carries every permission you gave it on every
repository you chose. Create one at
<https://github.com/settings/personal-access-tokens/new?name=ghsr&administration=write>,
choose the resource owner and repositories, check the permission from the
table, and set an expiry. Save it to a file with `chmod 600`, or point
`auth.token.env` at an environment variable (ghsr removes it from its own
environment once read, so `docker` never inherits it).

### Keeping the key encrypted

`ghsr secret import` moves the key (or a token) out of a plain file into
encrypted storage and points the config at it:

| | Store | Who can read it | What it protects against |
|---|---|---|---|
| Linux (systemd **250+**: Ubuntu 24.04, Debian 12, RHEL 9) | **systemd credentials**: `/etc/credstore.encrypted/ghsr-app-key`, encrypted with the machine's TPM if it has one plus a host key only root can read | systemd decrypts it at start for the ghsr service only (`LoadCredentialEncrypted=`), into a private in-memory directory; root can decrypt it with `systemd-creds` | the key at rest: backups, a copied disk, and (with a TPM) the file on another machine. Not root, and not code running as the service account while it runs |
| macOS | **login keychain** (item "ghsr", account `ghsr-app-key`) | any process running as you while your keychain is unlocked (when you're logged in, which is when the LaunchAgent runs): ghsr reads it with `/usr/bin/security`, which the item trusts | the key at rest: Time Machine and other backups, and a disk without FileVault. Not code running as you |

So this is about keeping the key off disk in the clear, not about hiding it
from your own account: anything that can run code as the account ghsr runs
as can read it either way. Run ghsr as a dedicated account to narrow that.

Ubuntu 22.04 ships systemd 249, which has no `systemd-creds`; `ghsr secret
import` says so and leaves your file alone. Keep a `chmod 600` file there.

**Moving an existing key file (Linux, ghsr running as a root service):**

```sh
sudo ghsr secret import /root/github_credential --remove-source
sudo ghsr service install         # adds LoadCredentialEncrypted= and restarts (waits for running jobs; --force to cancel them)
sudo ghsr doctor                  # "credential ... key from systemd-creds:ghsr-app-key"
```

`import` checks the file is a valid key, encrypts it, reads it back to make
sure, and rewrites the config line that pointed at the file:

```yaml
    private_key_secret: systemd-creds:ghsr-app-key   # was private_key_file: /root/github_credential
```

With `--remove-source` it then overwrites and deletes the file (only once the
config no longer needs it). On SSDs and copy-on-write filesystems old blocks
can survive an overwrite, so if the file sat on disk for a long time, also
consider generating a new key in the App settings, importing that, and
deleting the old one.

**macOS:** the same, without `sudo`; it goes to the keychain:

```sh
ghsr secret import ~/.config/ghsr/app.pem --remove-source
ghsr service restart
```

Notes:

- systemd credentials need a **system** unit (`sudo ghsr service install`,
  which is what you get as root; add `--system --user ghsr` for a dedicated
  account). A user unit can't load them, and `ghsr service install`
  says so.
- Outside the service, only root can decrypt the credential: run `ghsr up`,
  `doctor` and `config check` with `sudo`, or let the service do it.
- With a TPM, the credential only decrypts on this machine. Keep your own
  backup of the key (or be ready to generate a new one in the App settings).
- A token works the same way: `sudo ghsr secret import token-file` stores
  `ghsr-token` and sets `auth.token.secret`.
- Starting fresh: `ghsr secret import app.pem`, then
  `ghsr config init ... --app-id N --installation-id N --key-secret systemd-creds:ghsr-app-key`.
- `ghsr secret delete --name ghsr-app-key` removes it.

## Configuration

`~/.config/ghsr/config.yaml` by default (`$XDG_CONFIG_HOME` is honoured);
`/etc/ghsr/config.yaml` when running as root; `-c` or `$GHSR_CONFIG` to use
another. Relative paths inside resolve against the file's directory. ghsr
refuses a config file, or a directory holding one, that other users can
write. Every setting, with defaults, is in
[examples/config.yaml](examples/config.yaml). In short:

```yaml
auth:
  github_app: {app_id: 123456, installation_id: 7890123, private_key_file: app.pem}

image:
  auto_update: daily       # off | daily | weekly
  min_age: 72h             # adopt a runner release once it is this old
  extra: node.Dockerfile   # optional, see "Adding tools to the image"

network:
  firewall: true           # refuse to start if it can't be enforced
  allow_dns: []            # LAN resolvers, if the host uses one

runners:
  - name: app
    repository: you/app
    labels: [app]          # at least one label of your own
    count: 2               # runners waiting for jobs at once
    resources: {cpus: 2, memory: 4g, max_job_duration: 6h}
  - name: org
    organization: your-org
    runner_group: ghsr     # a group limited to the repositories it serves
    labels: [your-org-ghsr]
```

Unknown keys are errors, so a typo doesn't quietly fall back to a default.
Each pool needs a label of its own, so a workflow that asks only for
`self-hosted` doesn't land on it by accident.

### Public repositories

ghsr refuses to serve a **public** repository, or an organization runner
group that allows public repositories, unless the runner sets
`allow_public: true`: anyone who can open a pull request from a fork could
run code on your machine. It checks at start and every five minutes, and
stops a pool whose repository or group becomes public.

## Keeping the image current

The runner image is built **locally** from a Dockerfile embedded in ghsr, on
top of GitHub's official `ghcr.io/actions/actions-runner` (the image Actions
Runner Controller uses), pinned by digest.

- `ghsr up` checks for a newer runner release at start and then daily (or
  weekly, per `image.auto_update`). When there is one it rebuilds and the
  **next job of every runner starts from the new image**. Running jobs
  finish on the old one; nothing restarts. Old images are pruned after a
  successful build.
- A version is adopted only when its image is published on ghcr.io, it is
  a full (not pre-) release on
  [actions/runner](https://github.com/actions/runner/releases), it is at
  least `image.min_age` old (default 72h), and it has the same major
  version. A new major version is reported, not applied.
- If a build fails (registry down, network), ghsr keeps running jobs on the
  image it has and retries in an hour.
- `ghsr image update` does the same check on demand; `ghsr image prune`
  removes old versions.
- `image.runner_version: 2.339.0` pins a version and turns updates off.

Staying current matters: GitHub stops sending jobs to self-hosted runners
that fall too far behind, and an outdated image makes the runner download
and self-update at the start of every job.

The image is tagged `localhost/ghsr-runner`, a name Docker can never pull
from a registry, and ghsr runs jobs by image ID with `--pull=never`, so a
look-alike image on Docker Hub can't stand in for it. A new ghsr release
also ships a newer pinned default.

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
- **Reach the LAN, the host, cloud metadata or IPv6.** Each job runs in
  the network namespace of a small holder container, and before the job
  starts ghsr loads iptables rules into that namespace (through a
  short-lived helper with only `NET_ADMIN`). They reject `10/8`,
  `172.16/12`, `192.168/16`, `100.64/10` (CGNAT, Tailscale), `169.254/16`
  (including `169.254.169.254`), the other reserved ranges, the Docker
  gateway (the host) and anything in `network.block`; IPv6 is dropped.
  DNS goes only to Docker's resolver and `network.allow_dns`. Internet
  access is allowed. The job itself has no capabilities, so it can't
  change the rules.
- **Run forever or fill the host.** `max_job_duration` (default 6h) stops
  a container; memory includes swap; PIDs are limited; `disk` caps the
  writable layer where the storage driver supports it.
- **Talk to other runners.** Each pool has its own network with
  inter-container traffic disabled.
- **Use Docker.** No socket is mounted. (Docker-in-Docker for trusted jobs
  is on the roadmap.)

What a job **can** do: use CPU, memory and PIDs up to the per-runner limits,
reach the internet, and read its own JIT runner config (every runner works
this way; it is good for this one ephemeral runner only).

The rules live inside the job's own network namespace, so they work the
same with Docker Engine on Linux, Docker Desktop, OrbStack, Colima and
rootless Docker, and ghsr needs no root on the host. ghsr checks the rules
load before it registers any runner; if they don't, it refuses to start
(set `network.firewall: false` to run without them, for example for your
own private repositories on a laptop). On AWS, also set the instance's
IMDSv2 hop limit to 1.

You are responsible for the host: a dedicated machine or VM, OS updates,
and rotating a PAT if you use one. Anyone in the `docker` group is root on
the host in all but name, so run ghsr as a dedicated user and keep that
group small.

## Running in the background

`ghsr up` runs in the foreground until you stop it. To keep it serving jobs
without a terminal, restart it if it exits and start it again after a
reboot, install it as a service:

```sh
ghsr service install
```

| | What it installs | Starts | Logs |
|---|---|---|---|
| Linux | a systemd **user** unit, `~/.config/systemd/user/ghsr.service` | at boot (ghsr turns on [lingering](https://www.freedesktop.org/software/systemd/man/latest/loginctl.html) for you, or tells you the `sudo` command if your distribution doesn't allow it) | the journal |
| macOS | a **LaunchAgent**, `~/Library/LaunchAgents/dev.ghsr.plist` | at login | `~/Library/Logs/ghsr/ghsr.log`, rotated by ghsr at 10 MB (3 kept) |

No root needed. The service runs `ghsr up --config <your config>` with the
same `ghsr` binary, a `PATH` that finds `docker`, and your shell's
`DOCKER_HOST` or `DOCKER_CONTEXT` if set (rootless Docker, Colima). If
Docker isn't up yet, `ghsr up` exits and the service manager starts it
again until it is. On stop it gets two minutes to cancel running jobs and
remove their registrations.

```sh
ghsr service status            # installed? running? pid
ghsr logs -f                   # follow its output, job logs included
ghsr service restart           # e.g. after editing the config
ghsr service stop | start
ghsr service uninstall
```

After upgrading or moving `ghsr` or the config, run `ghsr service install`
again: it rewrites the unit and restarts the service only if the unit
changed (`--restart` restarts anyway). A restart cancels running jobs, so
`install` and `service restart` check GitHub first and refuse while any of
this config's runners is busy; wait, or pass `--force`. `ghsr service
status` and `ghsr doctor` read the installed unit and tell you when the
binary it runs is gone or replaced, or its config is missing.
`ghsr service install --print` shows the unit without installing it.

A config that reads its token from an environment variable
(`auth.token.env`) can't be used by a service, which doesn't get your
shell's variables; use `auth.token.file` or a GitHub App.

**Several configs:** give each a name.

```sh
ghsr -c ~/.config/ghsr/staging.yaml service install --name staging   # ghsr-staging.service / dev.ghsr.staging
ghsr logs -f --name staging
```

**Linux, dedicated account (recommended for a shared or always-on
host):** a system unit that runs as a user in the `docker` group, with the
config in that user's home directory.

```sh
sudo useradd --system --create-home --groups docker ghsr
sudo -u ghsr ghsr config init ...          # writes ~ghsr/.config/ghsr/config.yaml
sudo ghsr service install --system --user ghsr
ghsr logs -f --system                      # needs the systemd-journal or adm group, or sudo
```

The system unit is `/etc/systemd/system/ghsr.service`, starts at boot after
Docker, and uses `~ghsr/.config/ghsr/config.yaml` unless you pass `-c`.

Already running ghsr as root with `/etc/ghsr/config.yaml`? Run
`sudo ghsr service install` (no flags): as root it installs a system unit
that runs as root with that config. A dedicated account is still the safer
choice.

## Troubleshooting

```sh
ghsr doctor
```

checks everything ghsr depends on and says how to fix what isn't right:
the config, the credential (and, for a GitHub App, that the App ID matches
the key and this machine's clock is close to GitHub's, which App tokens
need), each pool's permission and public-repository safety, how many of
its runners GitHub sees online, Docker, whether the runner image is built
and current, that the egress firewall loads (the same check `ghsr up` makes
before it starts), and whether `ghsr up` is running in a terminal or as a
service. It exits non-zero when something would stop jobs from running.

## Commands

| Command | What it does |
|---|---|
| `ghsr init` | Guided setup: create the GitHub App from a manifest in your browser, store its key, install it, write and check the config. |
| `ghsr config init` | Write a starter config (`--repo` or `--org`, plus a credential). |
| `ghsr config check` | Validate the config, test the credential against every runner's scope, check public-repository safety and Docker. |
| `ghsr up` | Build the image if needed, keep every pool's runners waiting for jobs, update the image on schedule. |
| `ghsr service install` | Run `ghsr up` in the background: systemd user unit (or `--system`) on Linux, LaunchAgent on macOS. Also `uninstall`, `start`, `stop`, `restart`, `status`. |
| `ghsr secret import` | Encrypt the App key or a token (systemd credentials on Linux, keychain on macOS) and point the config at it. Also `delete`. |
| `ghsr logs` | The service's output (`-f` to follow, `-n` lines). |
| `ghsr doctor` | Check the config, credential, clock, GitHub access, Docker, image, firewall and service, with fixes. |
| `ghsr status` | Image version and digest, firewall mode and the job containers running now. |
| `ghsr down` | Stop this config's job containers and remove their registrations and networks (after a crash; Ctrl-C on `up` already cleans up, and `up` clears leftovers at start). |
| `ghsr image build` | Build now (`--runner-version` for a specific one). |
| `ghsr image update` | Rebuild if a newer runner is out. |
| `ghsr image prune` | Remove old images. |
| `ghsr version` | Print versions. |

## Development

```sh
go test ./...                                   # unit tests
go test -tags e2e -v ./internal/supervisor/     # real Docker, no root needed
```

The end-to-end test builds the embedded Dockerfile on a stand-in base image
whose `run.sh` reports what a job can see (uid, capabilities, sudo, files
from the previous job, whether the LAN, the host, metadata and IPv6 are
reachable, whether DNS works and whether it can change the firewall), runs
two runners through the supervisor against a fake GitHub, and checks a
graceful stop deregisters them. CI runs it on every pull request, plus a build
of the real image.

Roadmap: a guided `ghsr init` that creates the GitHub App through the App
manifest flow, Docker-in-Docker for trusted jobs, Sysbox.

Releases: [RELEASING.md](RELEASING.md).
