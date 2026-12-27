# ghsr runner image: GitHub's official runner image plus a little hardening.
#
# Built locally by `ghsr image build` / `ghsr image update`. ghsr replaces
# the FROM line with the runner version it is building (pinned by digest);
# the literal below is the default for this ghsr release, and Dependabot
# keeps it current in the ghsr repository. The file is self-contained (no
# build context needed), so ghsr can build it in one step together with a
# user's extra Dockerfile.
#
# What the base provides (it is what Actions Runner Controller uses):
# Ubuntu, the runner agent, git, curl, jq, unzip and the docker CLI.
FROM ghcr.io/actions/actions-runner:2.339.1@sha256:c42d2486c3e48af611257202bf1616cceaa916d5b56d5a1c84a5a138d206e84f AS ghsr-base

USER root

# zstd: lets actions/cache use zstd, as on GitHub-hosted runners.
# iptables: ghsr's firewall applies egress rules inside each job's network
#   namespace from a short-lived helper with CAP_NET_ADMIN. Job steps never
#   have that capability, so they can't change the rules.
# Then remove sudo entirely: jobs run as `runner` and must not be able to
# become root. A stub in its place says what to do instead.
RUN apt-get update \
 && apt-get install -y --no-install-recommends zstd ca-certificates iptables \
 && (gpasswd -d runner sudo || true) \
 && SUDO_FORCE_REMOVE=yes apt-get purge -y sudo \
 && rm -f /etc/sudoers \
 && rm -rf /etc/sudoers.d \
 && apt-get autoremove -y \
 && rm -rf /var/lib/apt/lists/*

COPY --chmod=0755 <<'EOF' /usr/local/bin/sudo
#!/bin/sh
echo "sudo: not available, ghsr jobs run without root. To install packages, add them to the runner image with image.extra: https://toilops.github.io/github-self-hosted-runners/guides/image/#adding-tools-to-the-image" >&2
exit 1
EOF

# Workspace and tool cache owned by `runner`; upstream makes $HOME
# world-writable, close that. The tool cache is in the image, not a volume:
# a shared cache would let one job swap a binary the next job runs.
RUN mkdir -p /home/runner/_work /opt/hostedtoolcache \
 && chown runner:runner /home/runner /home/runner/_work /opt/hostedtoolcache \
 && chmod 0750 /home/runner

ENV AGENT_TOOLSDIRECTORY=/opt/hostedtoolcache \
    RUNNER_TOOL_CACHE=/opt/hostedtoolcache \
    RUNNER_MANUALLY_TRAP_SIG=1

# Runs as `runner` (no root, no sudo, no capabilities). ghsr registered this
# runner from the host and passes its one-job just-in-time config in
# GHSR_JIT_CONFIG. The variable is unset before run.sh starts, but the
# config stays readable to job steps (run.sh's arguments, PID 1's
# environment), as on any runner; it is good for this one job only.
COPY --chmod=0755 <<'EOF' /usr/local/bin/ghsr-entrypoint
#!/bin/sh
set -eu
jit="${GHSR_JIT_CONFIG:?GHSR_JIT_CONFIG is not set; start this image with ghsr}"
unset GHSR_JIT_CONFIG
cd /home/runner
# RUNNER_MANUALLY_TRAP_SIG=1 (set in the image) makes run.sh forward
# SIGTERM to the listener, so `docker stop` cancels the job cleanly.
exec ./run.sh --jitconfig "$jit"
EOF

# No root at runtime: ghsr registers the runner from the host and hands the
# container only its one-job configuration.
USER runner
WORKDIR /home/runner
ENTRYPOINT ["/usr/local/bin/ghsr-entrypoint"]
