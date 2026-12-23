# Auto-deploy

Push a signed git tag. Your server notices it, tests the release next to the live version, and switches over only if it
is healthy. If something breaks after the switch, the old version comes back by itself.

Nothing connects in to the server. It only looks out to your git host, so it works behind a firewall, without open
ports, SSH keys in CI or a tunnel.

```text
$ git tag -s v1.4.0-prod -m "Release 1.4.0" && git push origin main v1.4.0-prod

$ sudo deployer status prod          # on the server, a few minutes later
prod
  running      v1.4.0-prod (commit 3f9c2ab871, since 2026-12-23 18:02)
  can restore  v1.3.2-prod, v1.3.1-prod
  highest      1.4.0 (only higher versions deploy by themselves)
  timer        every 15m
```

> **Status: new.** Automated tests cover the deploy steps, crashes at each of them, bad signatures and rollbacks. It has
> not run a real production site yet. Try it on staging first.

## What happens to a release

1. **Trust.** The tag must be signed by a key you listed on the server, be on your main branch, and contain the
   running version.
2. **Build.** Your `build` command runs in a new folder.
3. **Isolated check.** Your app starts as a second copy, on its own port and with its own test settings, and must pass
   its health check. If it fails, live is never touched.
4. **Switch.** Your `deploy` command makes it live.
5. **Live check.** Health is checked again. If it fails, the previous version is restored.

A failed release is never tried again by itself. The next higher version is.

## Install

You need a Linux server with systemd, git 2.34 or later and `ssh-keygen`.

```sh
go install github.com/inevitable-lettus/auto-deploy/cmd/deployer@latest
sudo install ~/go/bin/deployer /usr/local/bin/deployer
sudo deployer init
```

The [releases page](https://github.com/inevitable-lettus/auto-deploy/releases) will have ready-made programs from the
first release on.

## Set up

1. **Describe your project** in `/etc/deployer/deployer.toml`. `init` put a commented example there. A small one is:

   ```toml
   [defaults]
   repo = "https://github.com/example/shop.git"
   tags = "v{version}-{env}"

   [defaults.commands]
   build = ["./ops/build.sh"]
   candidate_start = ["./ops/candidate.sh", "start"]
   candidate_stop = ["./ops/candidate.sh", "stop"]
   deploy = ["./ops/deploy.sh"]

   [defaults.health]
   url = "http://127.0.0.1:{port}/healthz"

   [environments.prod]
   live = { port = 8080, env_file = "/etc/deployer/env/prod" }
   candidate = { port = 8081, env_file = "/etc/deployer/env/prod-candidate" }
   ```

   The scripts live in your project. Copy them from the [Docker Compose](examples/docker-compose) or the
   [plain systemd](examples/systemd) example.

2. **Write the two env files.** The candidate needs a **test** database, and no real emails or payments. The tool cannot
   check that for you.

   ```sh
   sudo install -m 640 -g deployer /dev/null /etc/deployer/env/prod
   sudo install -m 640 -g deployer /dev/null /etc/deployer/env/prod-candidate
   ```

3. **Trust your key.** On your own machine, use an SSH key to sign tags:

   ```sh
   git config --global gpg.format ssh
   git config --global user.signingKey ~/.ssh/id_ed25519.pub
   echo "$(git config user.email) namespaces=\"git\" $(cat ~/.ssh/id_ed25519.pub)"
   ```

   Put the line it prints in `/etc/deployer/allowed_signers` on the server. Add a second key too, in case you lose one.

4. **Check and start.**

   ```sh
   sudo deployer check
   sudo deployer init prod --fresh       # or, if v1.3.0-prod is already live: sudo deployer adopt prod v1.3.0-prod
   sudo deployer enable prod
   ```

## Every day

| You want to | Run |
| --- | --- |
| see what is running | `sudo deployer status` |
| deploy now, not in 15 minutes | `sudo deployer run prod` |
| see what would deploy | `sudo deployer run prod --dry-run` |
| go back | `sudo deployer rollback prod` |
| try a rejected version again | `sudo deployer retry prod v1.4.0-prod` |
| stop deploying for a while | `sudo deployer pause prod`, then `resume` |
| see why it failed | `sudo deployer logs prod` |

A rollback stays rolled back. Only a **higher** version than any that was ever live deploys by itself, so push
`v1.4.1-prod` to fix `v1.4.0-prod`.

## Know when it breaks

- **Heartbeats** tell you when the server goes silent. [healthchecks.io](https://healthchecks.io), Better Stack and
  any other service that takes a ping URL work, and you can use several.
- **GitHub issues** can report every failure, and close when it is fixed. They never contain log lines.

Both are a few lines in the [settings](docs/CONFIG.md).

## Limits

- **Database changes are not undone.** Each version must work with the database of the version after it.
- **A signed release is fully trusted.** Read [SECURITY.md](SECURITY.md).
- **It does not restart a crashed app.** Leave that to systemd or Docker.
- One environment on several servers, Kubernetes, macOS and Windows are not supported.
- Git submodules and Git LFS files are not fetched for you; fetch them in `build`.

**When to use something else:** if your server can reach GitHub and you already use GitHub Actions, a
[self-hosted runner](https://docs.github.com/en/actions/concepts/runners/self-hosted-runners) also needs no open port. This
tool is for when you want signed releases checked on the server itself, automatic restore, and no dependence on
one git host.

## Documents

- [Settings, and what your commands must do](docs/CONFIG.md)
- [Security](SECURITY.md) and [contributing](CONTRIBUTING.md)
- Background: [where this comes from](docs/CONTEXT.md), [the rollback bug](docs/ROLLBACK.md),
  [what was generic](docs/COUPLING.md), [the plan](docs/OPEN-SOURCE-PLAN.md)

MIT licence.
