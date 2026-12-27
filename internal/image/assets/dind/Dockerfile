# ghsr's Docker sidecar: a rootless Docker daemon for one job, used by
# runner pools with `docker: dind`. Built on the ghsr base image, so the
# paths the runner bind-mounts into job containers (its externals and the
# tool cache) exist at the same place here, and with the same `runner` user
# (uid 1001), so files that root in a container writes to the workspace
# belong to the job's own user.
ARG GHSR_BASE

# Docker's own static binaries, pinned; Dependabot keeps them current.
FROM docker.io/library/docker:29.10.2-dind-rootless@sha256:e56c5ebc87cf108b571f65b11955793eeeda593c7ef40565e368a222c28f9ad9 AS docker-dind

FROM ${GHSR_BASE}
USER root

# newuidmap and newgidmap get exactly the capability each needs, as file
# capabilities. Nothing else in the image keeps any (the runner image has a
# GStreamer helper with some), and nothing is setuid or setgid: no
# process in the sidecar can become the host's uid 0 by running a file.
RUN apt-get update \
 && apt-get install -y --no-install-recommends uidmap slirp4netns iproute2 libcap2-bin \
 && find / -xdev -type f -perm /6000 -exec chmod a-s {} + \
 && getcap -r / 2>/dev/null | sed 's/ [^ ]*$//' | xargs -r -d '\n' -n1 setcap -r \
 && setcap cap_setuid=ep /usr/bin/newuidmap \
 && setcap cap_setgid=ep /usr/bin/newgidmap \
 && rm -rf /var/lib/apt/lists/* \
 && echo runner:100000:65536 > /etc/subuid \
 && echo runner:100000:65536 > /etc/subgid

# /usr/bin/rootlesskit is the path Ubuntu's own AppArmor profile allows to
# create user namespaces.
COPY --from=docker-dind /usr/local/bin/rootlesskit /usr/bin/rootlesskit
COPY --from=docker-dind \
  /usr/local/bin/dockerd \
  /usr/local/bin/containerd-shim-runc-v2 \
  /usr/local/bin/runc \
  /usr/local/bin/docker \
  /usr/local/bin/docker-init \
  /usr/local/bin/docker-proxy \
  /usr/local/bin/

# The runner mounts /var/run/docker.sock into `container:` jobs and Docker
# actions; the daemon resolves that path here.
RUN install -d -o runner -g runner -m 0700 /home/runner/.ghsr-docker /run/user/1001 /home/runner/.local /home/runner/.local/share /home/runner/.local/share/docker \
 && ln -sf /home/runner/.ghsr-docker/docker.sock /run/docker.sock

COPY --chmod=0755 <<'SCRIPT' /usr/local/bin/ghsr-dockerd
#!/bin/sh
set -eu
# Some hosts have /dev/net/tun as root-only; ghsr opens up this container's
# own copy right after starting it.
i=0
until [ -w /dev/net/tun ]; do
  i=$((i + 1))
  [ "$i" -le 100 ] || { echo "ghsr-dockerd: /dev/net/tun is not usable" >&2; exit 1; }
  sleep 0.1
done
# timeout: the end of the line if ghsr dies and leaves this behind; 0 is none.
# --disable-host-loopback: containers can't reach the job's localhost.
# slirp4netns handles raw packets from containers outside their user
# namespace, so it has to run in its own sandbox: true, not auto.
exec timeout --kill-after=30 "${GHSR_MAX_SECONDS:-0}" \
  rootlesskit --net=slirp4netns --mtu=1500 --disable-host-loopback \
  --slirp4netns-sandbox=true --slirp4netns-seccomp=true \
  --port-driver=builtin --copy-up=/etc --copy-up=/run \
  dockerd --host=unix:///home/runner/.ghsr-docker/docker.sock
SCRIPT

ENV XDG_RUNTIME_DIR=/run/user/1001 \
    DOCKER_HOST=unix:///home/runner/.ghsr-docker/docker.sock

USER runner
ENTRYPOINT ["/usr/local/bin/ghsr-dockerd"]
