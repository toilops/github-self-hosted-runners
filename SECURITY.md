# Security policy

ghsr runs other people's workflow code on your machine, so its isolation
matters. Please report a weakness privately, not in a public issue.

## Reporting

Use [private vulnerability reporting](https://github.com/toilops/github-self-hosted-runners/security/advisories/new)
on this repository. Include the ghsr version (`ghsr version`), your OS and
Docker setup (Engine, Desktop, OrbStack, Colima, rootless), and steps to
reproduce. You'll get a reply within a week.

## In scope

- A job reaching the host, the LAN, cloud metadata or IPv6 with the
  firewall on.
- A job gaining root or capabilities, or reading the GitHub App key, PAT
  or installation token.
- A job affecting a later job (persistence across containers).
- ghsr running an image it didn't build, or serving a public repository
  without `allow_public`.

## Out of scope

- Anything a job can do with `network.firewall: false` or
  `allow_public: true`.
- Users in the `docker` group, or root, on the host.
- Weaknesses in Docker, the kernel or `actions/runner` itself (report those
  upstream).

## Supported versions

Only the latest release gets fixes.
