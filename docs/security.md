# Security model

What a job **can't** do:

- **See the credential.** The App key or PAT stays on the host; containers
  get a one-job JIT config, removed from the environment before job steps
  run.
- **Become root.** Jobs run as uid 1001; `sudo` is removed from the image;
  `no-new-privileges`; every capability dropped (`CapEff: 0`).
- **Leave anything behind.** Each job is a new container from the image,
  with no volumes; the next job starts clean. The tool cache is in the
  image, not a shared volume.
- **Reach the LAN, the host, cloud metadata or IPv6.** Each job runs in
  the network namespace of a small holder container, and before the job
  starts ghsr loads iptables rules into that namespace (through a
  short-lived helper with only `NET_ADMIN`). They reject `10/8`,
  `172.16/12`, `192.168/16`, `100.64/10` (CGNAT, Tailscale), `169.254/16`
  (including `169.254.169.254`), the other reserved ranges, the Docker
  gateway (the host) and anything in `network.block`; IPv6 is dropped.
  DNS goes only to Docker's resolver and `network.allow_dns`. Internet
  access is allowed. The job itself has no capabilities, so it can't
  change the rules.
- **Run forever or fill the host.** `max_job_duration` (default 6h) stops
  a container; memory includes swap; PIDs are limited; `disk` caps the
  writable layer where the storage driver supports it.
- **Talk to other runners.** Each pool has its own network with
  inter-container traffic disabled.
- **Use Docker**, unless the pool sets `docker: dind`. The host's socket is
  never mounted either way.

What a job **can** do: use CPU, memory and PIDs up to the per-runner limits,
reach the internet, and read its own JIT runner config (every runner works
this way; it is good for this one ephemeral runner only).

## What `docker: dind` gives up

[Docker in jobs](guides/docker.md) is off by default because it makes the
wall between a job and the host thinner. Each job gets a second container
running its own rootless Docker daemon, and the job controls that daemon.
The job's own container stays exactly as above. The daemon's container
differs from it in these ways:

| | Job | Its Docker daemon |
|---|---|---|
| User | uid 1001 | uid 1001; containers it starts use uids 100000-165535 |
| Capabilities | none | none held; `SETUID` and `SETGID` can be gained, only by `newuidmap` and `newgidmap` |
| `no-new-privileges` | on | **off**, for those two programs; nothing in the image is setuid |
| seccomp | Docker's allow list | **a deny list**: kernel modules, `bpf`, `io_uring`, `perf`, `kexec`, keyrings, clocks and the like, and all sockets but Unix, IP, netlink and packet ones |
| AppArmor | Docker's profile | **none** of Docker's |
| `/proc` and `/sys` masks | on | **off**; `/sys` stays read-only |
| `--privileged` | no | no |

In practice the job can create user namespaces, and be root inside them.
That isn't root on the host, but it reaches much more kernel code (mounts,
netfilter, overlayfs), where most Linux privilege escalation bugs have been
found. With `docker: off` a job needs a hole in a narrow slice of the kernel
to get out; with `docker: dind` it needs one in a wide slice. So:

- Use it only where you trust everyone whose code the jobs run. That is
  everyone who can push; anyone who can open a pull request from a fork, if
  a private repository runs workflows for those; and the authors of the
  actions, packages and base images the jobs use. Pin actions to a commit.
  ghsr refuses it together with `allow_public: true`.
- Give it its own pool, and send only the jobs that need Docker there.
- Keep the host's kernel patched, and prefer a dedicated machine or VM.
  Containers in jobs use the host's uids 100000-165535, which Ubuntu also
  gives its first user for rootless containers.
- Never run `docker exec --user 0` in a daemon's container (`ghsr-…-docker`)
  while its job runs. With the `/proc` masks off, uid 0 there is root on the
  host. Jobs can't become it: they are held to uid 1001 and 100000-165535.

What stays the same, and is tested end to end on every pull request:

- **The firewall covers the containers too.** The daemon runs inside the
  job's network namespace, so builds and containers, with any capability and
  on any Docker network, send through the same rules and can't change them.
  Sockets the rules don't see, such as vsock to a hypervisor, are refused.
- **Nothing is shared.** The daemon, its images, build cache and volumes are
  created for one job and deleted with it.
- **The host's root stays out of reach.** Containers can't write host
  settings under `/proc/sys` or create device nodes.

## Where the firewall runs

The rules live inside the job's own network namespace, so they work the
same with Docker Engine on Linux, Docker Desktop, OrbStack, Colima and
rootless Docker, and ghsr needs no root on the host. ghsr checks the rules
load before it registers any runner; if they don't, it refuses to start
(set `network.firewall: false` to run without them, for example for your
own private repositories on a laptop). On AWS, also set the instance's
IMDSv2 hop limit to 1.

You are responsible for the host: a dedicated machine or VM, OS updates,
and rotating a PAT if you use one. Anyone in the `docker` group is root on
the host in all but name, so run ghsr as a dedicated user and keep that
group small.
