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
bind mounts of the workspace work, published ports are on the job's
`localhost`, and the egress firewall covers everything the daemon runs. Some
things differ from GitHub-hosted runners; see [What to know](#what-to-know). The daemon is deleted with the job, along with its images, build cache
and volumes.

If the daemon stops while a runner waits or works, for example because it
ran out of memory, ghsr logs why, stops that runner and starts a new pair.

ghsr builds the daemon's image locally, like the runner image, from Docker's
release pinned in ghsr. **Docker and runc are updated only by a new ghsr
release**, and the Ubuntu packages next to them only when the image is
rebuilt, so keep ghsr current and run `ghsr image build` now and then.

## What the host needs

- **A regular Docker daemon.** It can't run inside rootless Docker or one
  with `userns-remap`, though the rest of ghsr can.
- **cgroup v2**, which current distributions use. On cgroup v1 GitHub's
  runner refuses `services:` and `container:` jobs; `docker build` works.
- **User namespaces and `/dev/net/tun`.** See
  [Troubleshooting](troubleshooting.md#common-problems) if one is missing.
- **Disk space, ideally on a file system of its own.** Nothing limits what a
  job stores: one runaway build can fill the disk that holds Docker's data
  (`/var/lib/docker`) and stop every pool on the machine. Putting that
  directory on a separate file system protects the rest of the host. ghsr
  doesn't start a job with less than 5 GB free there.

`ghsr doctor` checks these by starting a daemon.

## What to know

- **Leave out `docker run --user`.** With `-u $(id -u)` a container can't
  write to the workspace, because its uid 1001 is a different user outside
  it. It isn't needed either: files that root writes in a container belong to
  the job's own user.
- **Containers can't reach the job's `localhost`**, not with
  `--network host` or `host.docker.internal` either. To test an app from a
  container (Cypress, Playwright, k6, ZAP), run the app in a container too,
  on the same Docker network. The other way round works: the job reaches
  published ports on `localhost`.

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
  live in Docker volumes, which that limit doesn't cover.
- **Each daemon takes a few seconds to start.** A waiting runner already has
  one, but when jobs are queued, the next one waits for the last daemon to
  be removed and a new one to start.
- **`container:` jobs don't see tools from `image.extra`**, including those
  baked into the tool cache. They get what is in their own image.
- `docker compose` isn't in the runner image. Add it with
  [`image.extra`](image.md#adding-tools-to-the-image) if you need it.
- 32-bit x86 programs that open sockets the old way (`socketcall`) have no
  network in containers.
