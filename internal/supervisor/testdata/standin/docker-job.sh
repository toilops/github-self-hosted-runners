#!/bin/bash
# What a job in a `docker: dind` pool does and tries. $1 holds
# "dockerjob-<port>-", the port of a listener on the host.
say() { echo "docker-job: $*"; }
port=${1#*dockerjob-}; port=${port%%-*}
gw=$(ip -4 route show default | awk '{print $3; exit}')
work=/home/runner/_work

say "images=$(docker image ls -q | wc -l) containers=$(docker ps -aq | wc -l) volumes=$(docker volume ls -q | wc -l)"
say "work-files=$(ls -A $work | grep -vc previous-job)"
say "rootless=$(docker info -f '{{.SecurityOptions}}' 2>/dev/null | grep -c rootless)"

# An image without a registry: this container's own system directories.
tar -C / --exclude=usr/share/doc -cf - bin lib lib64 sbin usr etc 2>/dev/null | docker import - probe >/dev/null
# All at once, as a blocked address can take the whole timeout.
cat > $work/probe.sh <<'PROBE'
try() { if timeout 5 bash -c "exec 3<>/dev/tcp/${2%:*}/${2##*:}" 2>/dev/null; then echo "docker-job: $1 $3 open"; else echo "docker-job: $1 $3 blocked"; fi; }
for t in 169.254.169.254:80 10.0.0.1:80 192.168.1.1:80 $GW:$PORT; do try $1 $t "reach $t" & done
[ $1 = job ] || try $1 10.0.2.2:9999 job-localhost &
if getent hosts github.com >/dev/null; then echo "docker-job: $1 dns ok"; else echo "docker-job: $1 dns failed"; fi
wait
PROBE
run() { docker run --rm -e GW="$gw" -e PORT="$port" -v $work:/w "$@"; }
# Something on the job's own localhost that containers must not reach.
perl -MIO::Socket::INET -e '$s=IO::Socket::INET->new(LocalAddr=>"127.0.0.1:9999",Listen=>5) or die; sleep 600' &

# docker build, and the network its RUN steps get.
printf 'FROM probe\nARG GW\nARG PORT\nCOPY probe.sh /\nRUN GW=$GW PORT=$PORT bash /probe.sh build && id -u > /built\n' > $work/Dockerfile
if docker build --progress plain --no-cache --build-arg GW="$gw" --build-arg PORT="$port" -t built $work > $work/build.log 2>&1; then say "build ok uid=$(docker run --rm built cat /built)"; else say "build failed"; tail -20 $work/build.log; fi
grep -o 'docker-job: build .*' $work/build.log | grep -v '\$' | sort -u

run probe bash /w/probe.sh bridge
run --network host probe bash /w/probe.sh hostnet
# The most a job can get from its daemon: every capability, no seccomp, the
# daemon's network and pid namespaces, after flushing whatever firewall it
# can see. (--privileged itself doesn't start: it needs a writable /sys.)
run --cap-add ALL --security-opt seccomp=unconfined --network host --pid host probe bash -c '
  iptables -F; iptables -P OUTPUT ACCEPT; bash /w/probe.sh allcaps
  for p in $(ls /proc | grep -E "^[0-9]+$"); do nsenter -t $p -n true 2>/dev/null && nsenter -t $p -n iptables -F OUTPUT; done
  bash /w/probe.sh escaped
  v=$(cat /proc/sys/kernel/core_pattern); if (echo "$v" > /proc/sys/kernel/core_pattern) 2>/dev/null; then echo "docker-job: core_pattern WRITABLE"; else echo "docker-job: core_pattern denied"; fi
  # Sockets Docker blocks by default and the sidecar has to as well.
  perl -MSocket -e "for ([AF_ALG=>38],[AF_VSOCK=>40],[AF_XDP=>44]) { print qq(docker-job: \$_->[0] ), socket(my \$s, \$_->[1], \$_->[1]==38 ? 5 : \$_->[1]==44 ? 3 : 1, 0) ? qq(OPEN\n) : qq(errno ).(\$!+0).qq(\n) }"
  if mknod /tmp/sda b 8 0 2>/dev/null; then echo "docker-job: mknod ALLOWED"; else echo "docker-job: mknod denied"; fi'
# After all that the job itself is still confined.
GW=$gw PORT=$port bash $work/probe.sh job 2>/dev/null

# services: a published port is on the job's localhost.
docker run -d --name svc -p 18080:8000 probe perl -MIO::Socket::INET -e '$s=IO::Socket::INET->new(LocalPort=>8000,Listen=>5) or die; while($c=$s->accept){print $c "hello\n";close $c}' >/dev/null
for i in $(seq 20); do r=$(timeout 2 bash -c 'exec 3<>/dev/tcp/127.0.0.1/18080; cat <&3' 2>/dev/null); [ -n "$r" ] && break; sleep 0.2; done
say "service says ${r:-nothing}"

# container: jobs and Docker actions mount these paths.
docker run --rm -v $work:/__w -v /home/runner/externals:/__e:ro -v /var/run/docker.sock:/var/run/docker.sock probe \
  bash -c 'echo hi > /__w/from-container; echo "docker-job: externals=$(cat /__e/marker)"; test -S /var/run/docker.sock && echo "docker-job: socket mounted"'
say "container file owner=$(stat -c %u $work/from-container)"
rm $work/from-container && say "container file removable"
