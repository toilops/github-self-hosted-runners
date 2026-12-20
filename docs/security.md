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
- **Use Docker.** No socket is mounted. (Docker-in-Docker for trusted jobs
  is on the roadmap.)

What a job **can** do: use CPU, memory and PIDs up to the per-runner limits,
reach the internet, and read its own JIT runner config (every runner works
this way; it is good for this one ephemeral runner only).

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
