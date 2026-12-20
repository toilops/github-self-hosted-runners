# A Mac

ghsr runs on macOS with Docker Desktop, OrbStack or Colima, with no root.
The per-job firewall works there too, because the rules live in each job's
own network namespace inside the Docker VM.

## 1. Install and configure

```sh
docker info >/dev/null && echo docker ok      # Docker Desktop, OrbStack or Colima running
ghsr config init --repo you/app --labels app-mac \
  --app-id 123456 --installation-id 7890123 --key ~/.config/ghsr/app.pem
ghsr config check
```

Jobs run in Linux containers, so the runners are labelled `linux` and
`arm64` on Apple silicon, not `macOS`. They are for Linux jobs that you want
to run on your Mac's hardware.

## 2. Move the key into the keychain

```sh
ghsr secret import ~/.config/ghsr/app.pem --remove-source
```

The key goes into your login keychain (item "ghsr", account
`ghsr-app-key`) and the config now says
`private_key_secret: keychain:ghsr-app-key`. This protects the key at rest
(backups, a disk without FileVault), not from code running as you.

## 3. Run it at login

```sh
ghsr service install
ghsr service status
ghsr logs -f            # ~/Library/Logs/ghsr/ghsr.log, rotated at 10 MB
```

The LaunchAgent is `~/Library/LaunchAgents/dev.ghsr.plist`. It starts when
you log in and picks up `DOCKER_HOST` or `DOCKER_CONTEXT` from your shell
when you install it, so Colima and OrbStack contexts work. If Docker isn't
running yet, ghsr exits and launchd starts it again until it is.

## Laptop tips

- Keep `count` low (1 or 2) and set `resources` so jobs leave room for you.
- `ghsr service stop` before a meeting, `ghsr service start` after.
- On your own private repositories, if the firewall can't load in your
  Docker setup, `network.firewall: false` runs jobs without it. ghsr
  otherwise refuses to start rather than run jobs unprotected.
