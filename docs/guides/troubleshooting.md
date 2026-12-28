# Troubleshooting

## Start with `ghsr doctor`

```sh
ghsr doctor
```

It checks everything ghsr depends on and says how to fix what isn't right:
whether a newer ghsr is out (it asks api.github.com, without your
credential), the config, the credential (and, for a GitHub App, that the App ID matches
the key and this machine's clock is close to GitHub's, which App tokens
need), each pool's permission and public-repository safety, how many of
its runners GitHub sees online, Docker, whether the runner image is built
and current, that the egress firewall loads (the same check `ghsr up` makes
before it starts), and whether `ghsr up` is running in a terminal or as a
service, and on which version. It exits non-zero when something would stop jobs from running.


Run it as the account that runs ghsr (with `sudo` if the service runs as
root or the key is in systemd credentials).

## Common problems

**Jobs stay queued.** The workflow's `runs-on` must match labels a pool
has. Every ghsr runner has `self-hosted`, `linux` and its architecture
(`x64` or `arm64`), plus the labels in your config. Check that the runners
show as online under *Settings → Actions → Runners* (`ghsr doctor` counts
them too).

**A runner pool is paused.** ghsr can't serve that pool, so it keeps the
others running and retries: every five minutes for a public repository or
runner group, or one whose visibility can't be checked, and sooner for other
errors. `ghsr status` and `ghsr doctor` say why, and the log repeats the
reason at each retry. If no pool can start,
`ghsr up` exits with an error instead.

**A pool is paused: public repository.** The repository is public, or the
organization runner group allows public repositories, or did until recently:
the pool stays paused for 25 hours after it is private again. See
[Public repositories](configuration.md#public-repositories).

**The firewall can't be enforced.** ghsr checks the per-job rules load
before it registers a runner and refuses to start if they don't. `ghsr
doctor` shows the error. On your own laptop, for your own private
repositories, you can set `network.firewall: false`.

**Docker in jobs doesn't start.** For a pool with `docker: dind`, ghsr
starts a job's Docker daemon before it registers the runner, so if the
daemon fails, the pool takes no jobs and the log says why. `ghsr doctor`
runs the same check. Rootless Docker needs user namespaces on the host:

- `sysctl user.max_user_namespaces` must not be 0, and on older Debian
  `kernel.unprivileged_userns_clone` must be 1.
- Ubuntu 24.04 and newer allow them only to programs with an AppArmor
  profile. The sidecar runs `/usr/bin/rootlesskit`, which Ubuntu's own
  profile (`/etc/apparmor.d/rootlesskit`) covers; check that it is there and
  loaded.
- `/dev/net/tun` must exist: `sudo modprobe tun`.
- The host's own Docker must be a regular one, not rootless and without
  `userns-remap`.
- 5 GB must be free where Docker keeps its data. `docker system df` shows
  what uses it.

**DNS fails inside jobs.** If this host resolves names through a LAN
resolver (a router, Pi-hole), add it to `network.allow_dns`; the firewall
otherwise only lets jobs reach Docker's resolver.

**App tokens are refused.** GitHub App tokens need this machine's clock to
be close to GitHub's. `ghsr doctor` reports the skew; turn on time sync.

**The service can't read the token.** A service doesn't get your shell's
environment, so `auth.token.env` doesn't work there. Use `auth.token.file`,
a GitHub App, or [an encrypted secret](credentials.md#keeping-the-key-encrypted).

**`config check` or `doctor` can't read the key.** A key in systemd
credentials only decrypts as root: run them with `sudo`, or let the service
do it.

**`ghsr secret import` says systemd-creds is missing.** It needs systemd
250 or newer (Ubuntu 24.04, Debian 12, RHEL 9). On Ubuntu 22.04 keep a
`chmod 600` key file.

**Leftover containers after a crash.** `ghsr up` clears them when it
starts; `ghsr down` does it now.

## Logs

```sh
ghsr logs -f            # the service's output, job logs included
ghsr logs -f --pool app # only one runner pool
ghsr up -v              # or run in the foreground with debug logging
```
