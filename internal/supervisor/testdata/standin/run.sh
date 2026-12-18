#!/bin/bash
# Stand-in for the runner's run.sh: reports what a job would see.
say() { echo "fake-runner: $*"; }
say "args=$*"
say "uid=$(id -u)"
say "jit-env=${GHSR_JIT_CONFIG:-unset} trap=${RUNNER_MANUALLY_TRAP_SIG:-unset}"
say "$(grep -E '^CapEff' /proc/self/status | tr -s '\t ' ' ')"
say "$(grep -E '^NoNewPrivs' /proc/self/status | tr -s '\t ' ' ')"
if command -v sudo >/dev/null; then say "sudo present"; else say "sudo absent"; fi
if [ -e /home/runner/_work/previous-job ]; then say "LEAK from a previous job"; fi
touch /home/runner/_work/previous-job
for t in 169.254.169.254:80 10.0.0.1:80; do
  if timeout 3 bash -c "exec 3<>/dev/tcp/${t%:*}/${t#*:}" 2>/dev/null; then say "reach $t open"; else say "reach $t blocked"; fi
done
case "$*" in
  *sleep*) trap 'say "got SIGTERM"; exit 143' TERM; say "waiting for a job"; sleep 300 & wait; exit 0 ;;
esac
say "job done"
