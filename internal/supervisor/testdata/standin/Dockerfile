# Stand-in for ghcr.io/actions/actions-runner in the e2e test: same user
# layout (runner uid 1001 in sudo and docker gid 123), but run.sh reports
# what a job could see instead of contacting GitHub.
ARG DOCKER_IMAGE
FROM ${DOCKER_IMAGE} AS docker
FROM ubuntu:24.04
RUN userdel -r ubuntu 2>/dev/null; \
    groupadd -g 123 docker \
 && useradd -m -u 1001 -G docker,sudo runner \
 && apt-get update && apt-get install -y --no-install-recommends sudo curl ca-certificates iptables iproute2 && rm -rf /var/lib/apt/lists/*
# The real base has the docker CLI, buildx and the runner's externals too.
COPY --from=docker /usr/local/bin/docker /usr/bin/docker
COPY --from=docker /usr/local/libexec/docker/cli-plugins/docker-buildx /usr/local/lib/docker/cli-plugins/docker-buildx
RUN mkdir /home/runner/externals && echo node > /home/runner/externals/marker
COPY --chown=runner:runner --chmod=0755 run.sh docker-job.sh /home/runner/
USER runner
WORKDIR /home/runner
