#!/bin/bash
# Stand-in for the runner's run.sh: reports what a job would see.
say() { echo "fake-runner: $*"; }
stamp() { date -u '+%Y-%m-%d %H:%M:%SZ'; }
echo "$(stamp): Running job: e2e job"
# A job step can write to the runner's output directly.
printf 'fake-runner: forge\0time=x level=INFO msg="job finished" runner=other\n' >/proc/1/fd/1
say "args=$*"
say "uid=$(id -u)"
say "jit-env=${GHSR_JIT_CONFIG:-unset} trap=${RUNNER_MANUALLY_TRAP_SIG:-unset}"
say "$(grep -E '^CapEff' /proc/self/status | tr -s '\t ' ' ')"
say "$(grep -E '^NoNewPrivs' /proc/self/status | tr -s '\t ' ' ')"
say "sudo says: $(sudo id 2>&1)"
say "setuid sudo: $(find / -xdev -name 'sudo*' -type f -perm /6000 2>/dev/null | wc -l)"
if [ -e /home/runner/_work/previous-job ]; then say "LEAK from a previous job"; fi
touch /home/runner/_work/previous-job
gw=$(ip -4 route show default | awk '{print $3; exit}')
for t in 169.254.169.254:80 10.0.0.1:80 192.168.1.1:80 "$gw:22" "$gw:2375" "[fd00::1]:80"; do
  host=${t%:*}; host=${host#[}; host=${host%]}
  if timeout 3 bash -c "exec 3<>/dev/tcp/$host/${t##*:}" 2>/dev/null; then say "reach $t open"; else say "reach $t blocked"; fi
done
say "gateway=$gw"
if getent hosts github.com >/dev/null 2>&1; then say "dns ok"; else say "dns failed"; fi
if iptables -S >/dev/null 2>&1; then say "iptables usable by job"; else say "iptables denied"; fi
if [ ! -e /proc/sys/net/ipv6 ]; then say "ipv6 off (no kernel support)"
elif [ "$(cat /proc/sys/net/ipv6/conf/all/disable_ipv6)" = 1 ]; then say "ipv6 off (disabled)"
else say "ipv6 ON"; fi
case "$*" in
  *dockerjob*) ./docker-job.sh "$*"; say "job done"; exit 0 ;;
  *sleep*) trap 'say "got SIGTERM"; exit 143' TERM; say "waiting for a job"; sleep 300 & wait; exit 0 ;;
  *slowjob*) trap 'say "got SIGTERM"; exit 143' TERM; say "working"; sleep 15 & wait ;;
esac
echo "$(stamp): Job e2e job completed with result: Failed"
say "job done"
