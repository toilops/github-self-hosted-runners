#!/bin/sh
# ghsr job container entrypoint. Runs as `runner` (no root, no sudo, no
# capabilities). ghsr registered this runner from the host and passes its
# one-job just-in-time config in GHSR_JIT_CONFIG; take it out of the
# environment so job steps don't inherit it, then run exactly one job.
set -eu
jit="${GHSR_JIT_CONFIG:?GHSR_JIT_CONFIG is not set; start this image with ghsr}"
unset GHSR_JIT_CONFIG
cd /home/runner
# RUNNER_MANUALLY_TRAP_SIG=1 (set in the image) makes run.sh forward SIGTERM
# to the listener, so `docker stop` cancels the job cleanly.
exec ./run.sh --jitconfig "$jit"
