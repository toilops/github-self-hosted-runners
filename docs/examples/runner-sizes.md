# Small and large runners

Two pools for the same repository, with different limits, picked by label.
Light jobs (lint, Terraform plan) take the small runners and builds take the
large one, so a slow build can't starve everything else.

```yaml title="config.yaml"
auth:
  github_app:
    app_id: 123456
    installation_id: 7890123
    private_key_file: app.pem

runners:
  - name: app-small
    repository: you/app
    labels: [app, lowcpu]
    count: 2
    resources:
      cpus: 2
      memory: 4g
      max_job_duration: 1h

  - name: app-large
    repository: you/app
    labels: [app, highcpu]
    count: 1
    resources:
      cpus: 4
      memory: 8g
      tmp_size: 4g
      max_job_duration: 6h
```

```yaml title=".github/workflows/ci.yml"
jobs:
  lint:
    runs-on: [self-hosted, lowcpu]
    steps:
      - uses: actions/checkout@v7
      - run: make lint

  build:
    runs-on: [self-hosted, highcpu]
    steps:
      - uses: actions/checkout@v7
      - run: make build
```

Pool names must be unique; labels can be shared between pools (`app` here),
but each pool needs at least one label of your own so that a job asking
only for `self-hosted` never lands on it by accident. The limits are per
runner, so the host above needs room for 2 × 2 + 4 = 8 CPUs and 16 GB at
full load. All resource settings are in the [config reference](../reference/config.md).
