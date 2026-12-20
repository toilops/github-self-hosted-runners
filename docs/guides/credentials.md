# Credentials

ghsr needs permission to register runners where they serve:

| Runners for | Permission |
|---|---|
| a repository | Repository → **Administration: Read and write** |
| an organization | Organization → **Self-hosted runners: Read and write** |

Repository *Administration* is a powerful permission (it can change
settings and delete the repository); it is the only one GitHub offers for
repository runners. That is why ghsr keeps the credential on the host, and
why a GitHub App is the better choice: ghsr asks GitHub for installation
tokens limited to one repository and to the runner permissions, each valid
for an hour.

**GitHub App (recommended).** `ghsr init --repo you/app` (or `--org
your-org`) does the steps below for you from a GitHub App manifest: you
confirm the App and the installation in your browser, and ghsr stores the
key and writes the config. On a server over SSH it prints the `ssh -L`
command that lets your laptop's browser reach it. By hand:

1. *Settings → Developer settings → GitHub Apps → New GitHub App*
   (organization settings for an org-owned App). Untick *Webhook → Active*.
   Grant only the permission above. Create it and note the **App ID**.
2. *Generate a private key* (downloads a `.pem`). Store it with
   `chmod 600`; ghsr refuses keys other users can read.
3. *Install App* on the account, choosing only the repositories it serves.
   The installation URL ends in the **Installation ID**.

One App can serve several accounts: give a runner its own
`installation_id` when it lives on a different account from the default.

**Fine-grained personal access token.** Quicker to set up, but it lives as
long as you let it and carries every permission you gave it on every
repository you chose. Create one at
<https://github.com/settings/personal-access-tokens/new?name=ghsr&administration=write>,
choose the resource owner and repositories, check the permission from the
table, and set an expiry. Save it to a file with `chmod 600`, or point
`auth.token.env` at an environment variable (ghsr removes it from its own
environment once read, so `docker` never inherits it).

## Keeping the key encrypted

`ghsr secret import` moves the key (or a token) out of a plain file into
encrypted storage and points the config at it:

| | Store | Who can read it | What it protects against |
|---|---|---|---|
| Linux (systemd **250+**: Ubuntu 24.04, Debian 12, RHEL 9) | **systemd credentials**: `/etc/credstore.encrypted/ghsr-app-key`, encrypted with the machine's TPM if it has one plus a host key only root can read | systemd decrypts it at start for the ghsr service only (`LoadCredentialEncrypted=`), into a private in-memory directory; root can decrypt it with `systemd-creds` | the key at rest: backups, a copied disk, and (with a TPM) the file on another machine. Not root, and not code running as the service account while it runs |
| macOS | **login keychain** (item "ghsr", account `ghsr-app-key`) | any process running as you while your keychain is unlocked (when you're logged in, which is when the LaunchAgent runs): ghsr reads it with `/usr/bin/security`, which the item trusts | the key at rest: Time Machine and other backups, and a disk without FileVault. Not code running as you |

So this is about keeping the key off disk in the clear, not about hiding it
from your own account: anything that can run code as the account ghsr runs
as can read it either way. Run ghsr as a dedicated account to narrow that.

Ubuntu 22.04 ships systemd 249, which has no `systemd-creds`; `ghsr secret
import` says so and leaves your file alone. Keep a `chmod 600` file there.

**Moving an existing key file (Linux, ghsr running as a root service):**

```sh
sudo ghsr secret import /root/github_credential --remove-source
sudo ghsr service install         # adds LoadCredentialEncrypted= and restarts (waits for running jobs; --force to cancel them)
sudo ghsr doctor                  # "credential ... key from systemd-creds:ghsr-app-key"
```

`import` checks the file is a valid key, encrypts it, reads it back to make
sure, and rewrites the config line that pointed at the file:

```yaml
    private_key_secret: systemd-creds:ghsr-app-key   # was private_key_file: /root/github_credential
```

With `--remove-source` it then overwrites and deletes the file (only once the
config no longer needs it). On SSDs and copy-on-write filesystems old blocks
can survive an overwrite, so if the file sat on disk for a long time, also
consider generating a new key in the App settings, importing that, and
deleting the old one.

**macOS:** the same, without `sudo`; it goes to the keychain:

```sh
ghsr secret import ~/.config/ghsr/app.pem --remove-source
ghsr service restart
```

Notes:

- systemd credentials need a **system** unit (`sudo ghsr service install`,
  which is what you get as root; add `--system --user ghsr` for a dedicated
  account). A user unit can't load them, and `ghsr service install`
  says so.
- Outside the service, only root can decrypt the credential: run `ghsr up`,
  `doctor` and `config check` with `sudo`, or let the service do it.
- With a TPM, the credential only decrypts on this machine. Keep your own
  backup of the key (or be ready to generate a new one in the App settings).
- A token works the same way: `sudo ghsr secret import token-file` stores
  `ghsr-token` and sets `auth.token.secret`.
- Starting fresh: `ghsr secret import app.pem`, then
  `ghsr config init ... --app-id N --installation-id N --key-secret systemd-creds:ghsr-app-key`.
- `ghsr secret delete --name ghsr-app-key` removes it.
