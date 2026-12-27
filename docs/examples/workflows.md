# Workflows

## Targeting ghsr runners

Every ghsr runner has the labels `self-hosted`, `linux` and its
architecture (`x64` or `arm64`), plus the labels in your config. A job runs
on a runner that has **all** the labels in its `runs-on`:

```yaml
runs-on: [self-hosted, app]            # any ghsr runner in the "app" pool
runs-on: [self-hosted, app, arm64]     # only if the host is arm64
```

## Falling back to GitHub-hosted runners

Read `runs-on` from a repository variable, so you can move a workflow to
ghsr (or back, if the host is down) without a commit:

```yaml title="examples/ci-self-hosted.yml"
--8<-- "examples/ci-self-hosted.yml"
```

Set the variable under *Settings → Secrets and variables → Actions →
Variables*:

```sh
gh variable set RUNS_ON --repo you/app --body '["self-hosted","linux","app"]'
gh variable delete RUNS_ON --repo you/app      # back to ubuntu-latest
```

A boolean switch reads well when several jobs use different pools:

```yaml
jobs:
  lint:
    runs-on: ${{ vars.SELFHOSTED_RUNNER == 'true' && fromJSON('["self-hosted","lowcpu"]') || 'ubuntu-latest' }}
  build:
    runs-on: ${{ vars.SELFHOSTED_RUNNER == 'true' && fromJSON('["self-hosted","highcpu"]') || 'ubuntu-latest' }}
```

## What jobs can expect

- A **fresh container** every time: no files from the last job, no
  leftover processes, no shared tool cache volume. Use `actions/cache` as
  you would on GitHub-hosted runners.
- **No `sudo`** and no root: jobs run as uid 1001. Install system packages
  into the image instead ([Node in the image](node-image.md)). A `sudo`
  stub says so in the job log.
- **No Docker by default.** `docker build`, `services:` and `container:`
  need a pool with [`docker: dind`](../guides/docker.md).
- **Internet, not the LAN.** Jobs reach the internet, but not private
  addresses, the host or cloud metadata ([Security model](../security.md)).
- `setup-*` actions work as usual and download into the job's container.
