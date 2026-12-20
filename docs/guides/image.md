# Runner image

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

ghsr rebuilds when the file changes. [The Node example](../examples/node-image.md)
bakes Node 22 and yarn into the tool cache so `actions/setup-node` finds
them without downloading. Keep baked tools root-owned so a job can't swap
a binary the next job runs, and don't bake in project dependencies.
