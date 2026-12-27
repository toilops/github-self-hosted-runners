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

## Public repositories

ghsr refuses to serve a **public** repository, or an organization runner
group that allows public repositories, unless the runner sets
`allow_public: true`: anyone who can open a pull request from a fork could
run code on your machine. It checks at start and every five minutes, and
pauses a pool whose repository or group becomes public, cancelling its
running jobs. The pool resumes by itself once a check shows it is private
again.

- If a check fails because GitHub can't be asked, a paused pool stays paused,
  and a pool that is serving keeps serving.
- Before you make a repository private again, cancel any runs that were queued
  while it was public. A resumed pool may otherwise pick them up.
- If no pool can be served when ghsr starts, `ghsr up` exits with an error
  instead of pausing. A background service is then restarted until one can.
