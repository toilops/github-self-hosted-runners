---
hide:
  - navigation
---

# ghsr

**GitHub self-hosted runners in Docker, one job per container.**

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

<div class="grid cards" markdown>

-   **Get started**

    ---

    Install ghsr, write a config and run your first job in a few minutes.

    [Quick start](getting-started/quick-start.md)

-   **Examples**

    ---

    Complete setups to copy: one repository, an organization, a Linux
    server, a Mac, extra tools in the image and the workflows that use them.

    [Examples](examples/index.md)

-   **Security model**

    ---

    What a job can and can't do, and what stays your responsibility.

    [Security model](security.md)

-   **CLI reference**

    ---

    Every command and flag, generated from the binary.

    [CLI reference](reference/cli/index.md)

</div>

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


## Why ghsr

- **One job, one container.** Nothing a job leaves behind reaches the next
  one: no files, no processes, no cached credentials.
- **The credential stays on the host.** Containers get a one-job JIT
  config, not the App key or token that can register more runners.
- **No LAN access.** A per-job firewall inside the job's own network
  namespace blocks private ranges, the host, cloud metadata and IPv6, with
  no root on the host.
- **A current image without effort.** ghsr rebuilds its image locally from
  GitHub's official runner image when a new runner release has settled, and
  the next job uses it. Nothing restarts.
- **Runs as a service.** systemd (user or system unit) on Linux, a
  LaunchAgent on macOS, with the App key in systemd credentials or the
  keychain.
