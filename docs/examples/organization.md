# An organization

Runners for several repositories in `your-org`, through an organization
runner group, so one pool serves them all.

## 1. Create a runner group

In the organization's *Settings → Actions → Runner groups*, create a group
named `ghsr`:

- **Repository access:** *Selected repositories*, only those the runners
  should serve.
- **Allow public repositories:** off. ghsr refuses to use a group that
  allows them, and checks again every five minutes
  ([why](../guides/configuration.md#public-repositories)).

## 2. Create the credential

=== "GitHub App (recommended)"

    Create the App in the organization's *Settings → Developer settings →
    GitHub Apps*, untick *Webhook → Active*, and under *Organization
    permissions* set **Self-hosted runners** to *Read and write*. Install
    it on the organization, then:

    ```sh
    ghsr config init --org your-org --runner-group ghsr --labels your-org-ghsr --count 3 \
      --app-id 123456 --installation-id 7890123 --key ~/.config/ghsr/app.pem
    ```

=== "Fine-grained token"

    Create a token at
    <https://github.com/settings/personal-access-tokens/new?name=ghsr>
    with `your-org` as the resource owner and **Organization permissions →
    Self-hosted runners: Read and write**, and set an expiry. Then:

    ```sh
    install -m 600 /dev/null ~/.config/ghsr/token && $EDITOR ~/.config/ghsr/token
    ghsr config init --org your-org --runner-group ghsr --labels your-org-ghsr --count 3 \
      --token-file ~/.config/ghsr/token
    ```

## 3. Check it and start

`--runner-group` puts the pool in the group; without it, the runners join
the organization's default group. The config now has:

```yaml title="~/.config/ghsr/config.yaml" hl_lines="10"
auth:
  github_app:
    app_id: 123456
    installation_id: 7890123
    private_key_file: app.pem

runners:
  - name: your-org
    organization: your-org
    runner_group: ghsr
    labels: [your-org-ghsr]
    count: 3
```

```sh
ghsr config check
ghsr up
```

## 4. Use them from any repository in the group

```yaml
jobs:
  build:
    runs-on: [self-hosted, your-org-ghsr]
```

## Serving another account too

The simplest way is a second App with its own config, run as a second
service. Each App stays private and keeps only the permission it needs:

```sh
ghsr -c ~/.config/ghsr/side-project.yaml init --repo you/side-project
ghsr -c ~/.config/ghsr/side-project.yaml service install --name side-project
```

One App can also serve both, with some setup on GitHub first:

1. In the App's settings, under *Permissions*, add what the new pool needs. The
   App above only has **Self-hosted runners** for organizations; a repository
   pool needs *Repository permissions* → **Administration**: *Read and write*,
   which also allows changing the repository's settings. Accounts that already
   have the App must accept the new permission.
2. Under *Advanced*, make the App public. A private App can only be installed on
   the account that owns it. Anyone on GitHub can install a public one; ghsr
   only uses the installations in its config, but your key then works for
   those accounts too.
3. Install the App on the other account, choosing the repository.

Then add the pool:

```sh
ghsr runner add --repo you/side-project --labels side-project
```

ghsr looks up that account's installation and gives the pool its own
`installation_id`:

```yaml
runners:
  - name: your-org
    organization: your-org
    runner_group: ghsr
    labels: [your-org-ghsr]
  - name: side-project
    repository: you/side-project
    installation_id: 2345678      # the App's installation on your user account
    labels: [side-project]
```
