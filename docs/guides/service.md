# Running in the background

`ghsr up` runs in the foreground until you stop it. To keep it serving jobs
without a terminal, restart it if it exits and start it again after a
reboot, install it as a service:

```sh
ghsr service install
```

| | What it installs | Starts | Logs |
|---|---|---|---|
| Linux | a systemd **user** unit, `~/.config/systemd/user/ghsr.service` | at boot (ghsr turns on [lingering](https://www.freedesktop.org/software/systemd/man/latest/loginctl.html) for you, or tells you the `sudo` command if your distribution doesn't allow it) | the journal |
| macOS | a **LaunchAgent**, `~/Library/LaunchAgents/dev.ghsr.plist` | at login | `~/Library/Logs/ghsr/ghsr.log`, rotated by ghsr at 10 MB (3 kept) |

No root needed. The service runs `ghsr up --config <your config>` with the
same `ghsr` binary, a `PATH` that finds `docker`, and your shell's
`DOCKER_HOST` or `DOCKER_CONTEXT` if set (rootless Docker, Colima). If
Docker isn't up yet, `ghsr up` exits and the service manager starts it
again until it is. On stop it gets two minutes to cancel running jobs and
remove their registrations.

```sh
ghsr service status            # installed? running? pid
ghsr logs -f                   # follow its output, job logs included
ghsr service restart --drain   # e.g. after editing the config
ghsr service stop | start
ghsr service uninstall
```

After upgrading or moving `ghsr` or the config, run `ghsr service install`
again: it rewrites the unit and restarts the service only if the unit
changed (`--restart` restarts anyway). A restart cancels running jobs, so
`install` and `service restart` check GitHub first and refuse while any of
this config's runners is busy: pass `--drain` to let the jobs finish first,
or `--force` to cancel them. `ghsr service status` and `ghsr doctor` read the
installed unit and tell you when the binary it runs is gone or replaced, or
its config is missing. `ghsr service install --print` shows the unit without
installing it.

## Letting jobs finish first

```sh
ghsr service restart --drain                 # finish running jobs, then restart
ghsr service stop --drain                    # finish running jobs, then stop
ghsr service install --drain                 # the same, if installing needs a restart
ghsr service restart --drain --timeout 30m   # cancel jobs still running after 30 minutes
```

With `--drain` the service takes no new jobs, removes its idle runners and
lets busy ones finish. The command waits for that before it restarts or stops
the service. GitHub decides which runners are idle: it refuses to remove one
that has a job, so a job that arrives just as the drain starts still runs.
Jobs queued in the meantime wait on GitHub until ghsr is back.

If GitHub can't be reached, ghsr can't tell which runners are idle. It keeps
them all and tries again, so an idle one can still get a job. The command says
what it is waiting for once a minute.

There is no time limit unless you pass `--timeout`, but
`resources.max_job_duration` still applies to each runner. If you interrupt the
command, the service still finishes its jobs. About a minute later it exits,
and systemd or launchd starts it again, so run `ghsr service stop --drain`
to the end if you want it to stay stopped.

`ghsr service stop` without `--drain` cancels running jobs. In a terminal,
the first Ctrl-C on `ghsr up` drains and the second cancels. To stop a job
you don't trust at once, use `ghsr service stop`, or press Ctrl-C twice.

A ghsr from before `--drain` can't be drained. The command says so and
changes nothing, so restart that one without `--drain` when no jobs are
running.

## Other setups

A config that reads its token from an environment variable
(`auth.token.env`) can't be used by a service, which doesn't get your
shell's variables; use `auth.token.file` or a GitHub App.

**Several configs:** give each a name.

```sh
ghsr -c ~/.config/ghsr/staging.yaml service install --name staging   # ghsr-staging.service / dev.ghsr.staging
ghsr logs -f --name staging
```

**Linux, dedicated account (recommended for a shared or always-on
host):** a system unit that runs as a user in the `docker` group, with the
config in that user's home directory.

```sh
sudo useradd --system --create-home --groups docker ghsr
sudo -u ghsr ghsr config init ...          # writes ~ghsr/.config/ghsr/config.yaml
sudo ghsr service install --system --user ghsr
ghsr logs -f --system                      # needs the systemd-journal or adm group, or sudo
```

The system unit is `/etc/systemd/system/ghsr.service`, starts at boot after
Docker, and uses `~ghsr/.config/ghsr/config.yaml` unless you pass `-c`.

Already running ghsr as root with `/etc/ghsr/config.yaml`? Run
`sudo ghsr service install` (no flags): as root it installs a system unit
that runs as root with that config. A dedicated account is still the safer
choice.
