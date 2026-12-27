# A dedicated Linux server

An always-on host serving jobs at boot: ghsr runs as its own account in the
`docker` group, as a systemd **system** unit, with the App key encrypted in
systemd credentials (systemd 250 or newer: Ubuntu 24.04, Debian 12, RHEL 9).

## 1. Create the account

```sh
sudo useradd --system --create-home --groups docker ghsr
```

Anyone in the `docker` group is effectively root on the host, so keep that
group to this account.

## 2. Write the config as that account

Copy the App's private key to the account, then write the config:

```sh
sudo install -o ghsr -g ghsr -m 700 -d ~ghsr/.config/ghsr
sudo install -o ghsr -g ghsr -m 600 app.pem ~ghsr/.config/ghsr/app.pem
sudo -u ghsr ghsr config init --repo you/app --labels app --count 2 \
  --app-id 123456 --installation-id 7890123 --key ~ghsr/.config/ghsr/app.pem
sudo -u ghsr ghsr config check
```

## 3. Encrypt the key

```sh
sudo ghsr -c ~ghsr/.config/ghsr/config.yaml secret import ~ghsr/.config/ghsr/app.pem --remove-source
```

This stores the key as `/etc/credstore.encrypted/ghsr-app-key` (bound to
the TPM when there is one), checks it decrypts, rewrites the config to
`private_key_secret: systemd-creds:ghsr-app-key` (the file stays owned by
`ghsr`), then overwrites and deletes the plain file.

## 4. Install the service

```sh
sudo ghsr service install --system --user ghsr
sudo ghsr -c ~ghsr/.config/ghsr/config.yaml doctor
ghsr logs -f --system        # needs the systemd-journal or adm group, or sudo
```

The unit is `/etc/systemd/system/ghsr.service`. It starts at boot after
Docker, runs `ghsr up` as `ghsr`, and gets the decrypted key in a private
in-memory directory through `LoadCredentialEncrypted=`.

## Upgrading ghsr

```sh
sudo install -m 0755 ghsr /usr/local/bin/ghsr
sudo ghsr service install --system --user ghsr     # restarts only if the unit changed
```

If jobs are running, `service install` and `service restart` refuse. Pass
`--drain` to let them finish first, or `--force` to cancel them.

## Already running as root?

If ghsr runs as root with `/etc/ghsr/config.yaml` and a key file:

```sh
sudo ghsr secret import /root/github_credential --remove-source
sudo ghsr service install       # system unit, as root, with LoadCredentialEncrypted=
sudo ghsr doctor                # "credential ... key from systemd-creds:ghsr-app-key"
```

## On AWS

Set the instance's IMDSv2 hop limit to 1 as well as relying on the
firewall, so nothing in a container can reach instance metadata.
