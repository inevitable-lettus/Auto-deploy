# Settings

Everything is in `/etc/deployer/deployer.toml` on the server. It is not in your repository on purpose: a release could
otherwise change the rules that decide whether it is trusted.

## Layers

| Layer | Applies to |
| --- | --- |
| `[defaults]` | every environment |
| `[groups.<name>]` | the environments with `group = "<name>"` |
| `[environments.<name>]` | that environment |

The lower row wins. Tables merge setting by setting; a list replaces the whole list above it. `{env}` in any text becomes
the environment's name. `deployer config show prod` prints the result and where each value came from.

So one block of defaults can serve everything, a group can serve a few, and an environment can still differ:

```toml
[groups.testing]
poll_every = "2m"

[environments.staging]
group = "testing"

[environments.demo]
group = "testing"
branch = "demo"
```

The same file can be copied to several servers. `deployer enable <env>` decides what runs on each one.

## Top of the file

| Setting | Default | |
| --- | --- | --- |
| `user` | `"deployer"` | the system user that runs your commands |
| `state_dir` | `"/var/lib/deployer"` | records, logs and releases |

## For each environment

| Setting | Default | |
| --- | --- | --- |
| `repo` | required | `https://`, `ssh://` or `git@host:path` |
| `branch` | `"main"` | a release's commit must be on it |
| `tags` | required | such as `"v{version}-prod"`; `{version}` is one to four numbers with dots |
| `poll_every` | `"15m"` | run `enable` again after changing it |
| `isolated_check` | `true` | see [below](#turning-off-the-isolated-check) |
| `keep_releases` | `3` | how many versions stay on the server, the running one included |
| `min_free_gb` | `2` | no deploy starts with less free disk space |
| `trust.signed_tags` | `true` | turning it off lets anyone who can push run code on your server |
| `trust.allowed_signers` | `"/etc/deployer/allowed_signers"` | |
| `git.token` | | a [secret](#secrets): a read-only token for a private `https://` repository |
| `git.ssh_key` | | a private key file for a private `ssh` repository |
| `live.port`, `candidate.port` | | used for `{port}` in `health.url` |
| `live.env_file`, `candidate.env_file` | | `NAME=value` lines given to your commands |
| `health.url` | | must answer 2xx; a redirect is a failure. `{port}` is the copy being checked |
| `health.host` | | sent as the `Host` header |
| `health.command` | | instead of a URL: exit code 0 is healthy |
| `health.timeout` | `"60s"` | the app must be healthy by then |
| `health.interval` | `"2s"` | |
| `health.passes_needed` | `3` | in a row |
| `timeouts.build` | `"30m"` | |
| `timeouts.candidate` | `"5m"` | for `candidate_start` and `candidate_stop` |
| `timeouts.deploy` | `"15m"` | |
| `timeouts.hook` | `"10m"` | for `before_` and `after_` commands |

## Commands

A command is a list, not a line of shell: `["./ops/build.sh", "--fast"]`. For shell features, write
`["sh", "-c", "a | b"]`. Commands run in the release's own folder, a fresh checkout.

| `commands.` | | What it must do |
| --- | --- | --- |
| `build` | required | build, without touching live |
| `candidate_start` | required | start a second copy on `$DEPLOYER_PORT`, then return |
| `candidate_stop` | required | remove that copy; must also work when there is none |
| `deploy` | required | make this release live; also used to restore an older one |
| `before_build`, `after_build` | | |
| `before_candidate`, `after_candidate` | | `after_candidate` runs while the healthy candidate is still up, so it is the place for a smoke test |
| `before_deploy`, `after_deploy` | | for example a database backup, and clearing a cache |
| `before_rollback`, `after_rollback` | | around every restore |

- **Exit codes of `deploy`:** 0 is live. 10 is "refused, nothing changed". Any other code means that live may have
  changed, so the previous version is restored. Return an error if the switch did not happen: the live check
  cannot see that the old version is the one answering.
- **A failed `before_` command** stops the release. When the tool restores a version after a failed release, a failed
  `before_rollback` is only a warning, because getting live back matters more.
- **A failed `after_build` or `after_candidate`** stops the release too, because live has not changed yet. A failed
  `after_deploy` or `after_rollback` is only a warning.
- **`deploy` must hand the app to systemd, Docker or similar.** A program that it leaves running itself is stopped when
  the run ends.

They receive the env file of their target, and:

| Variable | |
| --- | --- |
| `DEPLOYER_ENV` | `prod` |
| `DEPLOYER_TAG`, `DEPLOYER_VERSION`, `DEPLOYER_COMMIT` | `v1.4.0-prod`, `1.4.0`, the full commit |
| `DEPLOYER_ACTION` | `deploy` or `restore` |
| `DEPLOYER_TARGET` | `candidate` or `live`; not set for `build` |
| `DEPLOYER_PORT`, `DEPLOYER_ENV_FILE` | of the target, when set |

`build` never receives live settings, and neither does the candidate.

## Turning off the isolated check

Some projects cannot run two copies. They can set `isolated_check = false`, and then need no candidate settings.

**This removes the main protection.** New releases go live without being tested first. A broken one stays live until the
check after the switch fails and the previous version is back. `status`, `check` and every run warn about it.

## Secrets

The settings file never contains a secret, so you can share it. A secret is one of:

| Form | |
| --- | --- |
| `{ file = "/etc/deployer/secrets/git-token" }` | recommended; refused if other users can read the file |
| `{ env = "GIT_TOKEN" }` | a variable of the tool's own process |
| `{ command = ["op", "read", "op://..."] }` | for password managers |

To create one: `sudo install -m 640 -g deployer /dev/null /etc/deployer/secrets/git-token`, then edit it.

Your app's own secrets stay in its env files.

## Heartbeats

A run pings each service when it starts and when it ends. The service alerts you when the pings stop.

```toml
[[defaults.heartbeat]]
service = "healthchecks"      # or "betterstack"
url = { file = "/etc/deployer/secrets/{env}-heartbeat" }

[[defaults.heartbeat]]
service = "custom"            # any other: one address per event; start and fail are optional
success = { file = "/etc/deployer/secrets/{env}-ping-ok" }
fail = { file = "/etc/deployer/secrets/{env}-ping-fail" }
```

- Finding nothing new is a success. A rejected release, or live being down, is a failure.
- When a run cannot do its work, for example because the git host cannot be reached, no result is sent. A short problem
  then stays quiet, and a long one alerts you. Set the service's grace time to a few times `poll_every`.
- Every environment needs its own address. `check` refuses a shared one.

## GitHub issues

```toml
[defaults.github]
issues = true
repo = "example/shop"
token = { file = "/etc/deployer/secrets/github-issues-token" }   # fine-grained: only Issues, read and write
```

One issue is opened for each failed release, for live being down, and after three runs in a row that could not do
their work. They close when it is fixed. Issues about refused tags stay open, because someone should look at them.
If GitHub cannot be reached, the report is sent later. In a public repository, these issues are public.

For GitHub Enterprise Server, set `api_url`.

## What the tool remembers

`/var/lib/deployer/<env>/` has the state, the history, the logs and the releases of one environment.

- **Highest** is the highest version that was ever switched live. It never goes down, which is why a rollback stays
  rolled back.
- **Rejected** belongs to one exact tag. If you forgot to sign a tag, delete it and push it again.
- **After a deploy or rollback done without this tool**, run `deployer adopt prod <tag>`, so that it knows what to restore.
- **If a run is cut short**, the next one cleans up. A build or isolated check is tried once more. A switch is undone.
