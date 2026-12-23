#!/bin/sh
# Make this release live. The same script restores an older release (DEPLOYER_ACTION=restore).
#
# Exit code 0: live. 10: refused, nothing changed. Anything else: the previous release is restored.
set -eu
app=/srv/shop
new="$app/releases/$DEPLOYER_TAG-$DEPLOYER_COMMIT"

# The app runs as another user, which cannot read the deployer's own folder, so it gets a copy.
rm -rf "$new.tmp"
cp -R . "$new.tmp" || exit 10
if [ -e "$new" ]; then # restoring, or deploying again
  rm -rf "$new.tmp"
else
  mv "$new.tmp" "$new" || exit 10
fi

ln -sfn "$new" "$app/current.new"
mv -T "$app/current.new" "$app/current"
sudo systemctl restart shop

# Keep the newest five copies, and always the one that is live.
# shellcheck disable=SC2012 # the names are ours
ls -1dt "$app"/releases/* | tail -n +6 | while read -r old; do
  [ "$old" = "$new" ] || rm -rf "$old"
done
