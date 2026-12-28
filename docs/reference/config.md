---
edit_url: https://github.com/toilops/github-self-hosted-runners/edit/main/examples/config.yaml
---

# Config file

`~/.config/ghsr/config.yaml` by default (`$XDG_CONFIG_HOME` is honoured),
`/etc/ghsr/config.yaml` when running as root, or `-c` / `$GHSR_CONFIG`.
`ghsr config path` prints the one in use, and `ghsr config show` prints it
with every default filled in. Unknown keys are errors.

Every setting, with its default
([`examples/config.yaml`](https://github.com/toilops/github-self-hosted-runners/blob/main/examples/config.yaml)):

```yaml title="config.yaml"
--8<-- "examples/config.yaml"
```

See [Configuration](../guides/configuration.md) for how the pieces fit
together.
