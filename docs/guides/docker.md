# Docker in jobs

By default ghsr jobs have no Docker, so `docker build`, `services:`,
`container:` and Docker-based actions don't work. For repositories you
trust, a pool can give every job a Docker daemon of its own:

```yaml
runners:
  - name: app-docker
    repository: you/app
    labels: [app-docker]
    docker: dind
```

```yaml
jobs:
  image:
    runs-on: [self-hosted, app-docker]
    services:
      postgres:
        image: postgres:17
        env: {POSTGRES_PASSWORD: test}
        ports: ["5432:5432"]       # on localhost:5432 in the job
    steps:
      - uses: actions/checkout@v7
      - run: docker build -t app .
```

!!! warning "This makes the sandbox weaker"

    A job that controls a Docker daemon, even a rootless one, reaches much
    more of the host's kernel. Read
    [what `docker: dind` gives up](../security.md#what-docker-dind-gives-up)
    first. ghsr refuses it for pools with `allow_public: true`. Keep it in a
    separate pool, for the jobs that need it.

## How it works

Next to each job ghsr starts a second container with a **rootless Docker
daemon**. It isn't `--privileged`, and the host's Docker socket isn't
mounted anywhere. The two share the job's workspace and its network, so
bind mounts of the workspace and published ports work as they do on
GitHub-hosted runners, and the egress firewall covers everything the daemon
runs. The daemon is deleted with the job, along with its images, build cache
and volumes.

ghsr builds the daemon's image locally, like the runner image, from Docker's
release pinned in ghsr. A new ghsr release brings a newer Docker.

## What to know

- **Every job starts with an empty image cache**, so images are pulled each
  time. Log in to Docker Hub in the workflow if you hit its pull limits. To
  keep build layers between jobs, use a registry cache
  (`docker build --cache-from`/`--cache-to`).
- **Privileged containers don't start.** That includes the builder that
  `docker/setup-buildx-action` creates by default; set `driver: docker` to
  build with the job's daemon instead. `docker/setup-qemu-action` doesn't
  work either, so build each architecture on a machine that has it.
- **Bind mounts have to come from the workspace** (`$GITHUB_WORKSPACE` or
  `$RUNNER_TEMP`). The daemon has its own file system: other paths, such as
  `/tmp`, are its own and usually empty.
- **Resources count twice.** The daemon, with all its containers, gets the
  same `cpus`, `memory` and `pids_limit` as the job, on top of the job's. A
  pool with `count: 2` and `memory: 4g` can use 16 GB. Limits on single
  containers (`docker run --memory`) may be ignored.
- **`resources.disk` can't be combined with it.** Images and the workspace
  live in Docker volumes, which that limit doesn't cover, so leave the host
  room to spare.
- **Starting takes a few seconds**, before the runner registers, so a job
  doesn't wait for it.
- `docker compose` isn't in the runner image. Add it with
  [`image.extra`](image.md#adding-tools-to-the-image) if you need it.
- The host needs user namespaces and `/dev/net/tun`. `ghsr doctor` starts a
  daemon to check; see [Troubleshooting](troubleshooting.md#common-problems)
  if it can't.
