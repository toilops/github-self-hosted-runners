# Examples

Complete setups you can copy. Each one lists what to create on GitHub, the
config, the commands, and the workflow that uses the runners.

| Example | When to use it |
|---|---|
| [One private repository](repository.md) | Runners for a single repository, with a GitHub App. The usual start. |
| [An organization](organization.md) | Runners shared by several repositories through an organization runner group. |
| [Small and large runners](runner-sizes.md) | Two pools with different CPU and memory, chosen by label. |
| [Workflows](workflows.md) | `runs-on` for ghsr runners, and switching between them and GitHub-hosted runners without editing workflows. |
| [Node in the image](node-image.md) | Bake Node and yarn into the runner image so `actions/setup-node` doesn't download them every job. |
| [A dedicated Linux server](linux-server.md) | An always-on host: a dedicated account, a system service, the key in systemd credentials. |
| [A Mac](macos.md) | Docker Desktop, OrbStack or Colima, a LaunchAgent and the keychain. |

The files under
[`examples/`](https://github.com/toilops/github-self-hosted-runners/tree/main/examples)
in the repository, which also ship in every release archive, are included
here as they are.
