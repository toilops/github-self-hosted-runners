# ghsr runner image: GitHub's official runner image plus a little hardening.
#
# Built locally by `ghsr image build` / `ghsr image update`. ghsr replaces
# the FROM line with the runner version it is building (pinned by digest);
# the literal below is the default for this ghsr release, and Dependabot
# keeps it current in the ghsr repository.
#
# What the base provides (it is what Actions Runner Controller uses):
# Ubuntu, the runner agent, git, curl, jq, unzip and the docker CLI.
FROM ghcr.io/actions/actions-runner:2.339.0@sha256:10b27a808cadac719f97ba54e0aad3f97de2809fae33a9d7c0e7173147952359

USER root

# zstd lets actions/cache use zstd, as on GitHub-hosted runners. Then remove
# sudo entirely: jobs run as `runner` and must not be able to become root.
RUN apt-get update \
 && apt-get install -y --no-install-recommends zstd ca-certificates \
 && (gpasswd -d runner sudo || true) \
 && SUDO_FORCE_REMOVE=yes apt-get purge -y sudo \
 && rm -f /etc/sudoers \
 && rm -rf /etc/sudoers.d \
 && apt-get autoremove -y \
 && rm -rf /var/lib/apt/lists/*

# Workspace and tool cache owned by `runner`; upstream makes $HOME
# world-writable, close that. The tool cache is in the image, not a volume:
# a shared cache would let one job swap a binary the next job runs.
RUN mkdir -p /home/runner/_work /opt/hostedtoolcache \
 && chown runner:runner /home/runner /home/runner/_work /opt/hostedtoolcache \
 && chmod 0750 /home/runner

ENV AGENT_TOOLSDIRECTORY=/opt/hostedtoolcache \
    RUNNER_TOOL_CACHE=/opt/hostedtoolcache \
    RUNNER_MANUALLY_TRAP_SIG=1

COPY --chmod=0755 entrypoint.sh /usr/local/bin/ghsr-entrypoint

# No root at runtime: ghsr registers the runner from the host and hands the
# container only its one-job configuration.
USER runner
WORKDIR /home/runner
ENTRYPOINT ["/usr/local/bin/ghsr-entrypoint"]
