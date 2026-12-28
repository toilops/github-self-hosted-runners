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
    docker: off            # off | dind, see "Docker in jobs"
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
if the App isn't installed or lacks access. `--no-check` skips all of that, for
when GitHub can't be reached or you can't read the credential.

Only the pool's own lines change; your comments and layout stay. New pools get
the default resource limits. A running ghsr picks the change up when it
restarts. `ghsr service restart --drain` lets running jobs finish first,
including those in a pool you just removed.

Run these as the account that owns the config. For a service with a dedicated
account that is, for example, `sudo -u ghsr ghsr runner add --repo you/api`.

## Public repositories

ghsr refuses to serve a **public** repository, or an organization runner
group that allows public repositories, unless the runner sets
`allow_public: true`: anyone who can open a pull request from a fork could
run code on your machine. It checks at start and every five minutes, and
pauses a pool whose repository or group becomes public, cancelling its
running jobs.

- **Going private again:** a pull request from a fork may have queued jobs
  while the repository was public, and GitHub keeps them waiting for up to 24
  hours. So the pool stays paused for 25 hours after ghsr first sees it
  private again, then resumes by itself. To resume it sooner, cancel those
  runs on GitHub, then restart ghsr.
- **Any restart ends that wait**, including a reboot. Cancel the queued runs
  before you make the repository private.
- **When GitHub can't be asked**, a paused pool stays paused. A pool that is
  serving stops taking jobs after three failed checks in a row, about 15
  minutes. Running jobs finish, and it resumes after the next check that
  passes.
- If no pool can be served when ghsr starts, `ghsr up` exits with an error
  instead of pausing. A background service is then restarted until one can.
