# Example image.extra: Node 22 and yarn baked into the runner image, the way
# GitHub-hosted runners have them. ghsr builds this on top of its own image:
#
#   image:
#     extra: node.Dockerfile
#
# The first two lines are required. The directory holding this file is the
# build context. ghsr rebuilds when this file changes.
ARG GHSR_BASE
FROM ${GHSR_BASE}

USER root

# Unpacked in the tool-cache layout with the `.complete` marker, so
# `actions/setup-node` with `node-version: 22` finds it instead of
# downloading. Root-owned: jobs can run it but not modify it.
# Bump NODE_VERSION and both checksums together, from
# https://nodejs.org/dist/v<version>/SHASUMS256.txt
ARG NODE_VERSION=22.23.5
ARG NODE_SHA256_X64=c54118104acc524633b5abe106bbf44a53126ec8b4e5fa105cb92b5d7de8a1a1
ARG NODE_SHA256_ARM64=8bd3dc69eee8f3f226315a80d7d1d4faccf217a4c8fae500168ac2e38f3bdba3
ARG YARN_VERSION=1.22.22
RUN set -eux; \
    case "$(dpkg --print-architecture)" in \
      amd64) arch=x64;   sha256="$NODE_SHA256_X64" ;; \
      arm64) arch=arm64; sha256="$NODE_SHA256_ARM64" ;; \
      *) echo "unsupported architecture" >&2; exit 1 ;; \
    esac; \
    apt-get update; apt-get install -y --no-install-recommends libatomic1; rm -rf /var/lib/apt/lists/*; \
    tarball="node-v${NODE_VERSION}-linux-${arch}.tar.gz"; \
    curl -fsSLo "/tmp/$tarball" "https://nodejs.org/dist/v${NODE_VERSION}/$tarball"; \
    echo "$sha256  /tmp/$tarball" | sha256sum -c -; \
    dir="/opt/hostedtoolcache/node/${NODE_VERSION}/${arch}"; \
    mkdir -p "$dir"; \
    tar -xzf "/tmp/$tarball" -C "$dir" --strip-components=1 --no-same-owner; \
    rm "/tmp/$tarball"; \
    PATH="$dir/bin:$PATH" npm install --global --no-fund --no-audit "yarn@${YARN_VERSION}"; \
    PATH="$dir/bin:$PATH" npm cache clean --force; \
    touch "${dir}.complete"; \
    chown -R root:root /opt/hostedtoolcache/node; \
    chmod 1777 /opt/hostedtoolcache/node; \
    ln -s "$dir/bin/node" "$dir/bin/npm" "$dir/bin/npx" "$dir/bin/yarn" /usr/local/bin/; \
    node --version; yarn --version

USER runner
