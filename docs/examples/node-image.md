# Node in the image

Jobs can install Node with `actions/setup-node` every time, or you can bake
it into the runner image so it's already there. This example puts Node 22
and yarn in the runner's tool cache, where `setup-node` finds them without
downloading.

```yaml title="config.yaml"
image:
  extra: node.Dockerfile     # next to config.yaml
```

```dockerfile title="node.Dockerfile"
--8<-- "examples/node.Dockerfile"
```

Then:

```sh
ghsr image build     # or just restart ghsr up / the service
```

ghsr rebuilds when the file changes, and rebuilds your layers on top of
every new runner release automatically.

In a workflow, nothing changes:

```yaml
steps:
  - uses: actions/setup-node@v6
    with:
      node-version: 22         # found in the tool cache, no download
  - run: yarn install --frozen-lockfile
```

## Writing your own

The first two lines are required: ghsr passes its own image as `GHSR_BASE`.
Switch to `root` to install, and back to `runner` at the end:

```dockerfile
ARG GHSR_BASE
FROM ${GHSR_BASE}
USER root
RUN apt-get update && apt-get install -y --no-install-recommends postgresql-client \
 && rm -rf /var/lib/apt/lists/*
USER runner
```

Keep baked tools root-owned, so a job can't replace a binary the next job
runs, and don't bake in project dependencies: they belong in the job,
cached with `actions/cache`.
