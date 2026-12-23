#!/bin/sh
set -eu
docker build --tag "shop:$DEPLOYER_VERSION" .
