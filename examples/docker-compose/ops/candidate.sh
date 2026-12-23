#!/bin/sh
# Start or stop a second copy of the app, to test it before it goes live.
# The settings come from candidate.env_file: use a TEST database there, and turn off emails and payments.
set -eu
project="shop-$DEPLOYER_ENV-candidate"

case "$1" in
  start) docker compose --project-name "$project" up --detach ;;
  stop) docker compose --project-name "$project" down --volumes --remove-orphans ;;
esac
