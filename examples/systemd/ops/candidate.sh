#!/bin/sh
# Start or stop a second copy of the app, to test it before it goes live.
# The settings come from candidate.env_file: use a TEST database there, and turn off emails and payments.
set -eu
pid_file=.candidate.pid

case "$1" in
  start)
    PORT="$DEPLOYER_PORT" setsid nohup ./ops/start.sh > candidate.log 2>&1 < /dev/null &
    echo $! > "$pid_file"
    ;;
  stop) # must work when nothing is running
    [ -f "$pid_file" ] || exit 0
    pid="$(cat "$pid_file")"
    kill -- "-$pid" 2> /dev/null || true
    for _ in 1 2 3 4 5 6 7 8 9 10; do
      kill -0 -- "-$pid" 2> /dev/null || break
      sleep 1
    done
    kill -9 -- "-$pid" 2> /dev/null || true
    rm -f "$pid_file"
    ;;
esac
