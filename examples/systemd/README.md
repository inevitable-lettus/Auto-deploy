# A plain app run by systemd

A Node app is the example here. For another language, change `ops/build.sh` and `ops/start.sh`.

1. Copy `ops/` into your project and commit it. The scripts must be executable.
2. On the server, as root:

   ```sh
   useradd --system shop
   install -d -o deployer /srv/shop /srv/shop/releases
   cp shop.service /etc/systemd/system/ && systemctl enable shop
   echo 'deployer ALL=(root) NOPASSWD: /usr/bin/systemctl restart shop' > /etc/sudoers.d/deployer
   chmod 440 /etc/sudoers.d/deployer
   ```

3. In `/etc/deployer/deployer.toml`, use the commands of the example config. They already have these names.

The app runs as its own user, `shop`, so a bug in the app cannot change the deployer's records.
