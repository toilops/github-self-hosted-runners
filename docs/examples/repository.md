# One private repository

Two runners for `you/app`, using a GitHub App whose tokens ghsr limits to
that one repository.

## 1. Create the GitHub App

1. *Settings → Developer settings → GitHub Apps → New GitHub App*. Untick
   *Webhook → Active*.
2. Under *Repository permissions*, set **Administration** to
   *Read and write*. Nothing else.
3. Create it, note the **App ID**, then *Generate a private key*.
4. *Install App* on your account, choosing only `you/app`. The URL you land
   on ends in the **Installation ID**.

```sh
mkdir -p ~/.config/ghsr
mv ~/Downloads/*.private-key.pem ~/.config/ghsr/app.pem
chmod 600 ~/.config/ghsr/app.pem
```

[Credentials](../guides/credentials.md) explains the permission and the
fine-grained token alternative.

## 2. Write the config

```sh
ghsr config init --repo you/app --labels app --count 2 \
  --app-id 123456 --installation-id 7890123 --key ~/.config/ghsr/app.pem
```

That writes `~/.config/ghsr/config.yaml`, equivalent to:

```yaml title="~/.config/ghsr/config.yaml"
auth:
  github_app:
    app_id: 123456
    installation_id: 7890123
    private_key_file: app.pem     # relative to this file

runners:
  - name: app
    repository: you/app
    labels: [app]
    count: 2
```

Everything else takes its default: daily image updates, the egress
firewall on, 2 CPUs, 4 GB of memory and a 6 hour limit per job
([every setting](../reference/config.md)).

## 3. Check and start

```sh
ghsr config check      # credential, repository visibility, Docker
ghsr up                # first start builds the image (a few minutes)
```

Two runners named after the pool appear under the repository's
*Settings → Actions → Runners*, labelled `self-hosted`, `linux`, `x64` (or
`arm64`) and `app`.

## 4. Use them

```yaml title=".github/workflows/ci.yml"
name: ci
on: [pull_request]

jobs:
  test:
    runs-on: [self-hosted, app]
    steps:
      - uses: actions/checkout@v7
      - run: make test
```

## 5. Keep it running

```sh
ghsr service install    # systemd user unit on Linux, LaunchAgent on macOS
ghsr logs -f
```

Then consider moving the key into encrypted storage:
[A dedicated Linux server](linux-server.md) or [A Mac](macos.md).
