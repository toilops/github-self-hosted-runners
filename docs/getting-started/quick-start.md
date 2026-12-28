# Quick start

You need Docker, a user that can run `docker` (no root needed), and a
credential that can manage runners ([Credentials](../guides/credentials.md)). The
repository must be private, or the organization runner group must not
allow public repositories ([why](../guides/configuration.md#public-repositories)).

1. **Install ghsr** from a release, or with Go
   ([Install](install.md) covers verifying the download):

   ```sh
   go install github.com/toilops/github-self-hosted-runners/cmd/ghsr@latest
   ```

2. **Write a config.** The quickest way is `ghsr init --repo you/app` (or
   `--org your-org`): it creates a private GitHub App for ghsr in your
   browser, stores its key encrypted where it can (systemd credentials as
   root on Linux, the keychain on macOS), installs it and writes the config.
   Or, with a credential you already have:

   ```sh
   # GitHub App (recommended)
   ghsr config init --repo you/app --labels app \
     --app-id 123456 --installation-id 7890123 --key ~/.config/ghsr/app.pem

   # or a fine-grained PAT, for an organization
   ghsr config init --org your-org --labels your-org --token-file ~/.config/ghsr/token
   ```

   This writes `~/.config/ghsr/config.yaml`. Check it reaches GitHub and
   Docker:

   ```sh
   ghsr config check
   ```

3. **Start it.**

   ```sh
   ghsr up
   ```

   The first start builds the runner image (a few minutes). Then the runners
   appear under *Settings → Actions → Runners* and pick up jobs with:

   ```yaml
   runs-on: [self-hosted, app]
   ```

   Ctrl-C lets running jobs finish, removes the registrations and exits.
   Press it again to cancel the jobs instead.
   Only one `ghsr up` runs per config file.

4. **Run it in the background** once it works, so it keeps going without
   a terminal and starts at boot:

   ```sh
   ghsr service install
   ghsr logs -f
   ```

To serve another repository or organization later, use
[`ghsr runner add`](../guides/configuration.md#adding-and-removing-pools).

## Next

- [Credentials](../guides/credentials.md): create the GitHub App and keep its key encrypted.
- [Examples](../examples/index.md): complete setups to copy.
- [Configuration](../guides/configuration.md): every setting.
