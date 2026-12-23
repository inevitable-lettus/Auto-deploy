# An app run by Docker Compose

1. Copy `ops/` and `compose.yaml` into your project, next to its `Dockerfile`, and commit them. The scripts must be
   executable. The app inside the container listens on port 8080.
2. On the server, let the deployer use Docker: `sudo usermod -aG docker deployer`
3. In `/etc/deployer/deployer.toml`, use the commands of the example config. They already have these names.

- **The `docker` group is equivalent to root.** With it, a signed release can do anything on the server.
- **Old images are not deleted.** Add an `after_deploy` command that removes them, but keep the images of the releases
  that `deployer status` lists under "can restore". A rollback needs them.
