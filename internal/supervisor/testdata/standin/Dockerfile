# Stand-in for ghcr.io/actions/actions-runner in the e2e test: same user
# layout (runner uid 1001 in sudo and docker gid 123), but run.sh reports
# what a job could see instead of contacting GitHub.
FROM ubuntu:24.04
RUN userdel -r ubuntu 2>/dev/null; \
    groupadd -g 123 docker \
 && useradd -m -u 1001 -G docker,sudo runner \
 && apt-get update && apt-get install -y --no-install-recommends sudo curl ca-certificates iptables iproute2 && rm -rf /var/lib/apt/lists/*
COPY --chown=runner:runner --chmod=0755 run.sh /home/runner/run.sh
USER runner
WORKDIR /home/runner
