# Development

```sh
go test ./...                                   # unit tests
go test -tags e2e -v ./internal/supervisor/     # real Docker, no root needed
```

The end-to-end test builds the embedded Dockerfile on a stand-in base image
whose `run.sh` reports what a job can see (uid, capabilities, sudo, files
from the previous job, whether the LAN, the host, metadata and IPv6 are
reachable, whether DNS works and whether it can change the firewall), runs
two runners through the supervisor against a fake GitHub, and checks a
graceful stop deregisters them and that a drain lets a busy one finish. CI runs it on every pull request, plus a build
of the real image.

`TestE2EDocker` does the same for `docker: dind`: the job builds an image,
runs a service and a container with the workspace mounted, then tries to
reach the LAN and the host from a build, from containers and with every
capability its daemon can give. It runs with the firewall off as well, where
the same probes must succeed, so a dead network can't pass for a firewall.

Roadmap: Sysbox.

Releases: [Releasing](releasing.md).


## Documentation

This site is built from the `docs/` directory with
[Zensical](https://zensical.org). The [CLI reference](../reference/cli/index.md)
is generated from ghsr's own commands, so it always matches the binary:

```sh
go run ./tools/gendocs -out docs/reference/cli    # CLI reference pages
python3 -m venv .venv && .venv/bin/pip install -r docs/requirements.txt
.venv/bin/zensical serve                           # http://localhost:8000
```

Pages that show a file from `examples/` include it, so editing the example
updates the docs. CI builds the site on every pull request; the release
workflow publishes it to GitHub Pages once a release is published.
