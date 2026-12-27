# Configuration

`~/.config/ghsr/config.yaml` by default (`$XDG_CONFIG_HOME` is honoured);
`/etc/ghsr/config.yaml` when running as root; `-c` or `$GHSR_CONFIG` to use
another. Relative paths inside resolve against the file's directory. ghsr
refuses a config file, or a directory holding one, that other users can
write. Every setting, with defaults, is in
[examples/config.yaml](../reference/config.md). In short:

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

## Adding and removing pools

`ghsr runner` edits the `runners` list for you:

```sh
ghsr runner add --repo you/api --labels api
ghsr runner add --org your-org --runner-group ghsr --labels your-org-ghsr
ghsr runner list
ghsr runner remove api
```

`add` uses the credential already in the config. Before it writes anything it
checks that the credential can manage runners there. With a GitHub App it also
looks up the App's installation on that account, and prints the link to fix it
if the App isn't installed or can't reach the repository. `--no-check` skips
all of that.

Only the pool's own lines change; your comments and layout stay. New pools get
the default resource limits. A running ghsr picks the change up when it
restarts (`ghsr service restart`).

## Public repositories

ghsr refuses to serve a **public** repository, or an organization runner
group that allows public repositories, unless the runner sets
`allow_public: true`: anyone who can open a pull request from a fork could
run code on your machine. It checks at start and every five minutes, and
stops a pool whose repository or group becomes public.
