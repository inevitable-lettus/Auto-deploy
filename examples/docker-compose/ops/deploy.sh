#!/bin/sh
# Make this release live. The same script restores an older release (DEPLOYER_ACTION=restore).
#
# Exit code 0: live. 10: refused, nothing changed. Anything else: the previous release is restored.
set -eu
docker image inspect "shop:$DEPLOYER_VERSION" > /dev/null || exit 10
docker compose --project-name "shop-$DEPLOYER_ENV" up --detach --remove-orphans
